// Package names reads the name sources (qits-4994): the services that a
// project's wrapper lists as the origin of the names under its domain. The
// format is docs/name-sources.md of qits-deployments-goservice, the first
// source.
package names

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/netip"
	"regexp"
	"strings"

	"qits.wohlben.eu/qits-dns-service/internal/apigen"
	"qits.wohlben.eu/qits-dns-service/internal/records"
)

// What one answer may hold. A larger one is no valid list. A name that is
// new to the zone costs up to three calls of Hetzner's API, which allows
// 3600 an hour: MaxNames stays well below.
const (
	MaxBody      = 1 << 20
	MaxNames     = 300
	MaxAddresses = 16
)

var (
	// A name as the format has it. Which of them are refused is
	// records.ZoneName's to say; a trailing dot is one reason.
	wireName = regexp.MustCompile(`^(@|[a-z0-9_*-]{1,63}(\.[a-z0-9_*-]{1,63})*\.?)$`)
	fullName = regexp.MustCompile(`^[a-z0-9_-]{1,63}(\.[a-z0-9_-]{1,63})+$`)
	service  = regexp.MustCompile(`^[a-z0-9][a-z0-9_-]{0,62}$`)
)

// Parse reads a source's 200 for project. An error means that the answer is
// no valid list, so it says nothing about any name.
func Parse(body []byte, project string) ([]records.SourceName, error) {
	var in struct {
		Project string `json:"project"`
		Names   []struct {
			Name     string                     `json:"name"`
			Exposure string                     `json:"exposure"`
			Target   map[string]json.RawMessage `json:"target"`
		} `json:"names"`
	}
	dec := json.NewDecoder(bytes.NewReader(body))
	if err := dec.Decode(&in); err != nil {
		return nil, fmt.Errorf("the answer is not the format: %w", err)
	}
	if _, err := dec.Token(); err != io.EOF {
		return nil, errors.New("the answer goes on after the list")
	}
	if in.Project != project {
		return nil, fmt.Errorf("the answer is for the project %q", short(in.Project))
	}
	if in.Names == nil {
		return nil, errors.New("the answer has no names member")
	}
	if len(in.Names) > MaxNames {
		return nil, fmt.Errorf("the answer has %d names, more than %d", len(in.Names), MaxNames)
	}
	out := make([]records.SourceName, 0, len(in.Names))
	seen := map[string]bool{}
	for _, n := range in.Names {
		if len(n.Name) > 253 || !wireName.MatchString(n.Name) {
			return nil, fmt.Errorf("%q is no name", short(n.Name))
		}
		if seen[n.Name] {
			return nil, fmt.Errorf("%s is listed twice", short(n.Name))
		}
		seen[n.Name] = true
		exposure, err := apigen.ParseExposure(n.Exposure)
		if err != nil {
			return nil, fmt.Errorf("the exposure of %s is %q", short(n.Name), short(n.Exposure))
		}
		s := records.SourceName{Name: n.Name, Exposure: exposure.String()}
		if err := target(&s, n.Target); err != nil {
			return nil, fmt.Errorf("the target of %s: %w", short(n.Name), err)
		}
		out = append(out, s)
	}
	return out, nil
}

func target(s *records.SourceName, in map[string]json.RawMessage) error {
	known := 0
	for member, raw := range in {
		var err error
		switch member {
		case "addresses":
			known++
			if err = json.Unmarshal(raw, &s.Addresses); err != nil {
				break
			}
			if len(s.Addresses) == 0 || len(s.Addresses) > MaxAddresses {
				return fmt.Errorf("%d addresses, not 1 to %d", len(s.Addresses), MaxAddresses)
			}
			for i, v := range s.Addresses {
				a, err := netip.ParseAddr(v)
				if err != nil || a.Zone() != "" || a.Is4In6() {
					return fmt.Errorf("%q is no address", short(v))
				}
				s.Addresses[i] = a.String()
			}
		case "service":
			known++
			if err = json.Unmarshal(raw, &s.Service); err == nil && !service.MatchString(s.Service) {
				return fmt.Errorf("%q is no service name", short(s.Service))
			}
		case "cname":
			known++
			if err = json.Unmarshal(raw, &s.CNAME); err == nil && (len(s.CNAME) > 253 || !fullName.MatchString(s.CNAME)) {
				return fmt.Errorf("%q is no full name", short(s.CNAME))
			}
		}
		if err != nil {
			return err
		}
	}
	if known != 1 {
		return fmt.Errorf("%d known members, not one", known)
	}
	return nil
}

// short keeps a source's words out of the log beyond a name's length.
func short(s string) string {
	if len(s) > 80 {
		return strings.ToValidUTF8(s[:80], "") + "..."
	}
	return s
}
