package zone

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-dns-service/internal/apigen"
)

// The RRSet API client against a recording server: the paths, the bodies,
// the bearer, paging, and a refusal that names the status and the body but
// never the bearer.
func TestHetznerSpeaksTheRRSetAPI(t *testing.T) {
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Authorization") != "Bearer qits-jwt" {
			t.Errorf("bearer %q", r.Header.Get("Authorization"))
		}
		body, _ := io.ReadAll(r.Body)
		seen = append(seen, r.Method+" "+r.URL.RequestURI()+" "+string(body))
		switch {
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.RawQuery, "&page=1"):
			_, _ = io.WriteString(w, `{"rrsets":[{"name":"ci.qits","type":"CNAME","ttl":60,"labels":{"qits-exposure":"public"},"records":[{"value":"node.wohlben.eu."}]},
				{"name":"x","type":"A","ttl":60,"labels":{"someone":"else"},"records":[]}],"meta":{"pagination":{"next_page":2}}}`)
		case r.Method == http.MethodGet && strings.HasSuffix(r.URL.RawQuery, "&page=2"):
			_, _ = io.WriteString(w, `{"rrsets":[{"name":"@","type":"A","ttl":60,"labels":{"qits-exposure":"public"},"records":[{"value":"46.224.171.33"}]}],"meta":{"pagination":{"next_page":null}}}`)
		case r.Method == http.MethodGet:
			w.WriteHeader(http.StatusNotFound)
		case r.Method == http.MethodDelete:
			w.WriteHeader(http.StatusNotFound)
		case strings.HasSuffix(r.URL.Path, "/set_records"):
			w.WriteHeader(http.StatusUnprocessableEntity)
			_, _ = io.WriteString(w, `{"error": {"code": "invalid_input"}}`)
		default:
			w.WriteHeader(http.StatusCreated)
		}
	}))
	defer srv.Close()
	h := &Hetzner{API: srv.URL + "/hetzner/v1/", Zone: "wohlben.eu",
		Bearer: func(context.Context) (string, error) { return "qits-jwt", nil }}
	ctx := context.Background()

	owned, err := h.Owned(ctx)
	if err != nil || len(owned) != 2 || owned[0].Name != "ci.qits" || owned[1].Name != "@" {
		t.Fatalf("%v %+v", err, owned)
	}
	if !strings.Contains(seen[0], "/hetzner/v1/zones/wohlben.eu/rrsets?type=A&type=AAAA&type=CNAME&label_selector=qits-exposure%20in%20%28private%2Cpublic%29&per_page=100&page=1") {
		t.Fatal(seen[0])
	}
	if rr, err := h.Get(ctx, "@", "A"); err != nil || rr != nil {
		t.Fatal(rr, err)
	}
	if !strings.HasPrefix(seen[2], "GET /hetzner/v1/zones/wohlben.eu/rrsets/@/A ") {
		t.Fatal(seen[2])
	}
	if err := h.Create(ctx, "ci.qits", "CNAME", []string{"node.wohlben.eu"}, apigen.ExposurePublic); err != nil {
		t.Fatal(err)
	}
	var created map[string]any
	_ = json.Unmarshal([]byte(strings.SplitN(seen[3], " ", 3)[2]), &created)
	if created["ttl"] != float64(60) || created["labels"].(map[string]any)[OwnerLabel] != "public" ||
		created["records"].([]any)[0].(map[string]any)["value"] != "node.wohlben.eu." {
		t.Fatal(created)
	}
	if err := h.Delete(ctx, "*.qits", "A"); err != nil {
		t.Fatal("a delete of a missing RRSet is no error:", err)
	}
	if !strings.HasPrefix(seen[4], "DELETE /hetzner/v1/zones/wohlben.eu/rrsets/*.qits/A") {
		t.Fatal(seen[4])
	}
	err = h.SetRecords(ctx, "ci.qits", "A", []string{"100.96.0.1"})
	if err == nil || !strings.Contains(err.Error(), "HTTP 422") || !strings.Contains(err.Error(), "invalid_input") || strings.Contains(err.Error(), "qits-jwt") {
		t.Fatal(err)
	}
}
