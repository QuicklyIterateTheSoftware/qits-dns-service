package zone

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"sort"
	"strings"
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/apigen"
)

// selector is the label_selector for the ownership label with either value,
// Hetzner's set-based form.
var selector = OwnerLabel + " in (" + apigen.ExposurePrivate.String() + "," + apigen.ExposurePublic.String() + ")"

// bodyLimit is how much of a refusal's body reaches the error.
const bodyLimit = 300

const pageSize = 100

// Hetzner is Records through Hetzner Cloud's RRSet API: the qits-egress
// gateway's hetzner route with the service's idp bearer, or (the seed stack)
// api.hetzner.cloud with a Hetzner token.
//
// A refused call is an error naming the method, the path, the status and the
// body cut to 300 characters: what Hetzner, or the gateway in front of it,
// said is the diagnosis. The bearer is a header and never part of it.
type Hetzner struct {
	// API is the base, ending in /v1/.
	API string
	// Zone is the domain.
	Zone string
	// Bearer gives the bearer for each call.
	Bearer func(ctx context.Context) (string, error)
	// Client makes the calls; a plain client with a 30 s timeout when nil.
	// No platform headers: the request is bound for Hetzner, which reads only
	// the bearer.
	Client *http.Client
}

func (h *Hetzner) client() *http.Client {
	if h.Client != nil {
		return h.Client
	}
	return &http.Client{Timeout: 30 * time.Second}
}

func (h *Hetzner) rrsets() string { return "zones/" + escape(h.Zone, false) + "/rrsets" }

func (h *Hetzner) rrset(name, typ string) string {
	return h.rrsets() + "/" + escape(name, true) + "/" + escape(typ, true)
}

type wireRRSet struct {
	Name    string            `json:"name"`
	Type    string            `json:"type"`
	TTL     *int              `json:"ttl"`
	Labels  map[string]string `json:"labels"`
	Records []struct {
		Value string `json:"value"`
	} `json:"records"`
}

func (w wireRRSet) rrset() RRSet {
	r := RRSet{Name: w.Name, Type: w.Type, Labels: w.Labels}
	if w.TTL != nil {
		r.TTL = *w.TTL
	}
	if r.Labels == nil {
		r.Labels = map[string]string{}
	}
	for _, v := range w.Records {
		r.Values = append(r.Values, v.Value)
	}
	return r
}

// Owned implements Records.
func (h *Hetzner) Owned(ctx context.Context) ([]RRSet, error) {
	types := append([]string(nil), Types...)
	sort.Strings(types)
	var filter []string
	for _, t := range types {
		filter = append(filter, "type="+t)
	}
	var found []RRSet
	for page := 1; ; {
		path := fmt.Sprintf("%s?%s&label_selector=%s&per_page=%d&page=%d",
			h.rrsets(), strings.Join(filter, "&"), escape(selector, false), pageSize, page)
		body, _, err := h.call(ctx, http.MethodGet, path, nil, false)
		if err != nil {
			return nil, err
		}
		var res struct {
			RRSets []wireRRSet `json:"rrsets"`
			Meta   struct {
				Pagination struct {
					NextPage *int `json:"next_page"`
				} `json:"pagination"`
			} `json:"meta"`
		}
		if err := json.Unmarshal(body, &res); err != nil {
			return nil, fmt.Errorf("hetzner GET %s answered no RRSet list: %w", path, err)
		}
		// The selector and the type filter are the zone's; this is ours.
		for _, w := range res.RRSets {
			if r := w.rrset(); r.Owned() && isType(r.Type) {
				found = append(found, r)
			}
		}
		next := res.Meta.Pagination.NextPage
		if next == nil || *next <= page {
			return found, nil
		}
		page = *next
	}
}

// Get implements Records.
func (h *Hetzner) Get(ctx context.Context, name, typ string) (*RRSet, error) {
	body, status, err := h.call(ctx, http.MethodGet, h.rrset(name, typ), nil, true)
	if err != nil || status == http.StatusNotFound {
		return nil, err
	}
	var res struct {
		RRSet *wireRRSet `json:"rrset"`
	}
	if err := json.Unmarshal(body, &res); err != nil {
		return nil, fmt.Errorf("hetzner GET %s answered no RRSet: %w", h.rrset(name, typ), err)
	}
	if res.RRSet == nil {
		return nil, nil
	}
	r := res.RRSet.rrset()
	return &r, nil
}

// Create implements Records.
func (h *Hetzner) Create(ctx context.Context, name, typ string, values []string, exposure apigen.Exposure) error {
	_, _, err := h.call(ctx, http.MethodPost, h.rrsets(), map[string]any{
		"name": name, "type": typ, "ttl": TTL,
		"labels":  map[string]string{OwnerLabel: exposure.String()},
		"records": recordsBody(typ, values),
	}, false)
	return err
}

// SetRecords implements Records.
func (h *Hetzner) SetRecords(ctx context.Context, name, typ string, values []string) error {
	_, _, err := h.call(ctx, http.MethodPost, h.rrset(name, typ)+"/actions/set_records",
		map[string]any{"records": recordsBody(typ, values)}, false)
	return err
}

// ChangeTTL implements Records.
func (h *Hetzner) ChangeTTL(ctx context.Context, name, typ string) error {
	_, _, err := h.call(ctx, http.MethodPost, h.rrset(name, typ)+"/actions/change_ttl", map[string]any{"ttl": TTL}, false)
	return err
}

// SetLabels implements Records.
func (h *Hetzner) SetLabels(ctx context.Context, name, typ string, labels map[string]string) error {
	_, _, err := h.call(ctx, http.MethodPut, h.rrset(name, typ), map[string]any{"labels": labels}, false)
	return err
}

// Delete implements Records.
func (h *Hetzner) Delete(ctx context.Context, name, typ string) error {
	_, _, err := h.call(ctx, http.MethodDelete, h.rrset(name, typ), nil, true)
	return err
}

// recordsBody is the records body. A CNAME's value is absolute, so one without
// its trailing dot gets one: Hetzner would read it relative to the zone.
func recordsBody(typ string, values []string) []map[string]string {
	out := make([]map[string]string, 0, len(values))
	for _, v := range values {
		if typ == "CNAME" && !strings.HasSuffix(v, ".") {
			v += "."
		}
		out = append(out, map[string]string{"value": v})
	}
	return out
}

func (h *Hetzner) call(ctx context.Context, method, path string, body any, acceptMissing bool) ([]byte, int, error) {
	var r io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		if err != nil {
			return nil, 0, err
		}
		r = bytes.NewReader(raw)
	}
	req, err := http.NewRequestWithContext(ctx, method, h.API+path, r)
	if err != nil {
		return nil, 0, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	req.Header.Set("Accept", "application/json")
	if h.Bearer != nil {
		token, err := h.Bearer(ctx)
		if err != nil {
			return nil, 0, fmt.Errorf("hetzner %s %s: no bearer: %w", method, path, err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
	}
	res, err := h.client().Do(req)
	if err != nil {
		return nil, 0, fmt.Errorf("hetzner %s %s failed: %w", method, path, err)
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 4<<20))
	if res.StatusCode/100 == 2 || (acceptMissing && res.StatusCode == http.StatusNotFound) {
		return raw, res.StatusCode, nil
	}
	flat := strings.Join(strings.Fields(string(raw)), " ")
	if len(flat) > bodyLimit {
		flat = flat[:bodyLimit] + "..."
	}
	return nil, res.StatusCode, fmt.Errorf("hetzner %s %s failed with HTTP %d: %s", method, path, res.StatusCode, flat)
}

// escape percent-encodes v as Java's URLEncoder does (space as %20), the
// edge's spelling; with keepAt, "@" stays, so the apex is the path segment
// Hetzner documents.
func escape(v string, keepAt bool) string {
	var b strings.Builder
	for _, c := range []byte(v) {
		switch {
		case c >= 'a' && c <= 'z', c >= 'A' && c <= 'Z', c >= '0' && c <= '9',
			c == '.', c == '-', c == '*', c == '_':
			b.WriteByte(c)
		case c == '@' && keepAt:
			b.WriteByte(c)
		default:
			fmt.Fprintf(&b, "%%%02X", c)
		}
	}
	return b.String()
}
