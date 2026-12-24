package names

import (
	"fmt"
	"strings"
	"testing"

	"qits.wohlben.eu/qits-dns-service/internal/apigen"
	"qits.wohlben.eu/qits-dns-service/internal/records"
)

func list(names string) string { return `{"project":"acme","names":[` + names + `]}` }

func one(target string) string {
	return list(`{"name":"x","exposure":"private","target":` + target + `}`)
}

func TestAListIsReadAsTheFormatHasIt(t *testing.T) {
	got, err := Parse([]byte(`{"project":"acme","more":1,"names":[
		{"name":"@","exposure":"private","target":{"service":"dev-acme-landing"}},
		{"name":"api.dev","exposure":"private","note":"x","target":{"service":"dev-acme-api","weight":3}},
		{"name":"node1","exposure":"private","target":{"addresses":["100.96.0.4","FD00:0::4"]}},
		{"name":"www","exposure":"public","target":{"cname":"node.example.org"}}]}
	`), "acme")
	if err != nil {
		t.Fatal(err)
	}
	want := []records.SourceName{
		{Name: "@", Exposure: apigen.ExposurePrivate.String(), Service: "dev-acme-landing"},
		{Name: "api.dev", Exposure: apigen.ExposurePrivate.String(), Service: "dev-acme-api"},
		{Name: "node1", Exposure: apigen.ExposurePrivate.String(), Addresses: []string{"100.96.0.4", "fd00::4"}},
		{Name: "www", Exposure: apigen.ExposurePublic.String(), CNAME: "node.example.org"},
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("%+v", got)
	}
	if got, err := Parse([]byte(list("")), "acme"); err != nil || got == nil || len(got) != 0 {
		t.Fatalf("an empty list is a list: %v %v", got, err)
	}
}

func TestAnythingElseIsNoList(t *testing.T) {
	many := make([]string, MaxNames+1)
	for i := range many {
		many[i] = fmt.Sprintf(`{"name":"n%d","exposure":"private","target":{"service":"s"}}`, i)
	}
	if _, err := Parse([]byte(list(strings.Join(many[1:], ","))), "acme"); err != nil {
		t.Errorf("%d names: %v", MaxNames, err)
	}
	for what, body := range map[string]string{
		"nothing":           ``,
		"html":              `<html>`,
		"cut short":         `{"project":"acme","names":[{"name":"x"`,
		"two documents":     list("") + list(""),
		"another project":   `{"project":"other","names":[]}`,
		"no project":        `{"names":[]}`,
		"no names":          `{"project":"acme"}`,
		"null names":        `{"project":"acme","names":null}`,
		"an error":          `{"code":"unavailable","message":"x"}`,
		"too many names":    list(strings.Join(many, ",")),
		"a name twice":      list(many[0] + "," + many[0]),
		"no name":           list(`{"exposure":"private","target":{"service":"s"}}`),
		"upper case":        list(`{"name":"X","exposure":"private","target":{"service":"s"}}`),
		"an empty label":    list(`{"name":"a..b","exposure":"private","target":{"service":"s"}}`),
		"a space":           list(`{"name":"a b","exposure":"private","target":{"service":"s"}}`),
		"a long label":      list(`{"name":"` + strings.Repeat("a", 64) + `","exposure":"private","target":{"service":"s"}}`),
		"no exposure":       list(`{"name":"x","target":{"service":"s"}}`),
		"another exposure":  list(`{"name":"x","exposure":"both","target":{"service":"s"}}`),
		"no target":         list(`{"name":"x","exposure":"private"}`),
		"unknown target":    one(`{"mx":"mail"}`),
		"two targets":       one(`{"service":"s","cname":"a.b"}`),
		"a null target":     one(`{"service":null}`),
		"no addresses":      one(`{"addresses":[]}`),
		"no address":        one(`{"addresses":["10.0.0"]}`),
		"a scoped address":  one(`{"addresses":["fe80::1%eth0"]}`),
		"a mapped address":  one(`{"addresses":["::ffff:10.0.0.1"]}`),
		"many addresses":    one(`{"addresses":["10.0.0.1"` + strings.Repeat(`,"10.0.0.1"`, MaxAddresses) + `]}`),
		"a service's host":  one(`{"service":"a.example.org"}`),
		"a trailing dot":    one(`{"cname":"a.example.org."}`),
		"a relative cname":  one(`{"cname":"www"}`),
		"a target's number": one(`{"service":7}`),
	} {
		if got, err := Parse([]byte(body), "acme"); err == nil {
			t.Errorf("%s: read as %+v", what, got)
		}
	}
}

func TestTheAddressOfASource(t *testing.T) {
	for path, want := range map[string]string{
		"/deployments/api/names": "http://dev-x:8080/deployments/api/names?project=acme",
		"/n?kind=a":              "http://dev-x:8080/n?kind=a&project=acme",
		"//evil.example.org/x":   "", "http://evil.example.org/x": "", "x": "", "": "", "@evil/x": "",
	} {
		got, err := address("http://dev-x:8080", path, "acme")
		if got != want || (err == nil) != (want != "") {
			t.Errorf("%q: %q, %v", path, got, err)
		}
	}
}
