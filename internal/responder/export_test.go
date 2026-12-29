package responder

import (
	"compress/gzip"
	"context"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"github.com/miekg/dns"
	collog "go.opentelemetry.io/proto/otlp/collector/logs/v1"
	"google.golang.org/protobuf/proto"
	"qits.wohlben.eu/qits-integrations-golib/telemetry"
)

// logRecord is one log record as a collector gets it: its text and its string
// attributes.
type logRecord struct {
	body  string
	attrs map[string]string
}

// exported runs do with the service's own logger and returns what it sent to
// a collector. The way there is production's: telemetry.Setup, OTLP over HTTP.
func exported(t *testing.T, do func()) []logRecord {
	t.Helper()
	var mu sync.Mutex
	var got []logRecord
	collector := httptest.NewServer(http.HandlerFunc(func(_ http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/logs" {
			return
		}
		body := io.Reader(r.Body)
		if r.Header.Get("Content-Encoding") == "gzip" {
			z, err := gzip.NewReader(r.Body)
			if err != nil {
				t.Error(err)
				return
			}
			body = z
		}
		raw, err := io.ReadAll(body)
		var req collog.ExportLogsServiceRequest
		if err == nil {
			err = proto.Unmarshal(raw, &req)
		}
		if err != nil {
			t.Error(err)
			return
		}
		mu.Lock()
		defer mu.Unlock()
		for _, res := range req.ResourceLogs {
			for _, scope := range res.ScopeLogs {
				for _, l := range scope.LogRecords {
					rec := logRecord{l.Body.GetStringValue(), map[string]string{}}
					for _, kv := range l.Attributes {
						rec.attrs[kv.Key] = kv.Value.GetStringValue()
					}
					got = append(got, rec)
				}
			}
		}
	}))
	defer collector.Close()
	shutdown, err := telemetry.Setup(t.Context(), telemetry.Options{Endpoint: collector.URL, NoMetrics: true})
	if err != nil {
		t.Fatal(err)
	}
	do()
	if err := shutdown(context.Background()); err != nil { // sends what is left
		t.Fatal(err)
	}
	mu.Lock()
	defer mu.Unlock()
	return got
}

// Every record of a DNS socket names its view and its transport as plain
// strings (qits-5700: the view arrived as "unhandled: (responder.View) tunnel").
func TestTheExportedRecordsNameTheViewAndTheTransport(t *testing.T) {
	silent, err := net.ListenPacket("udp", "127.0.0.1:0") // bound, never read; nothing listens on TCP
	if err != nil {
		t.Fatal(err)
	}
	defer silent.Close()
	type key struct {
		body, view, transport, name string
	}
	for _, view := range []View{Overlay, Tunnel} {
		for _, kill := range []string{"udp", "tcp"} {
			t.Run(string(view)+"/"+kill, func(t *testing.T) {
				want := map[key]int{
					{"DNS query", string(view), "udp", "ci.qits.wohlben.eu."}:     1,
					{"DNS query", string(view), "tcp", "mirror.qits.wohlben.eu."}: 1,
					{"DNS socket stopped", string(view), kill, ""}:                1,
				}
				if view == Tunnel {
					want[key{"DNS query: SERVFAIL, the upstream did not answer", "tunnel", "udp", "udp.example.org."}] = 1
					want[key{"DNS query: SERVFAIL, the upstream did not answer", "tunnel", "tcp", "tcp.example.org."}] = 1
				}
				records := exported(t, func() {
					s := &Server{View: view, Addr: "127.0.0.1:0", Current: func() *Current { return current(true) },
						Upstreams: []string{silent.LocalAddr().String()}, Timeout: 100 * time.Millisecond, Log: telemetry.Logger("test")}
					if err := s.Listen(); err != nil {
						t.Fatal(err)
					}
					queries := []struct {
						network, addr, name string
					}{
						{"udp", s.UDPAddr(), "ci.qits.wohlben.eu."},
						{"tcp", s.TCPAddr(), "mirror.qits.wohlben.eu."},
					}
					if view == Tunnel {
						queries = append(queries,
							struct{ network, addr, name string }{"udp", s.UDPAddr(), "udp.example.org."},
							struct{ network, addr, name string }{"tcp", s.TCPAddr(), "tcp.example.org."},
						)
					}
					for _, tc := range queries {
						q := new(dns.Msg)
						q.SetQuestion(tc.name, dns.TypeA)
						if _, _, err := (&dns.Client{Net: tc.network, Timeout: 5 * time.Second}).Exchange(q, tc.addr); err != nil {
							t.Fatal(err)
						}
					}
					// Only the killed socket goes away under its server; the other shuts down cleanly.
					switch kill {
					case "udp":
						_ = s.udp.PacketConn.Close()
						if err := s.tcp.ShutdownContext(context.Background()); err != nil {
							t.Fatal(err)
						}
					case "tcp":
						_ = s.tcp.Listener.Close()
						if err := s.udp.ShutdownContext(context.Background()); err != nil {
							t.Fatal(err)
						}
					}
					s.serving.Wait()
				})
				got := map[key]int{}
				for _, r := range records {
					got[key{r.body, r.attrs["view"], r.attrs["network.transport"], r.attrs["name"]}]++
				}
				if !maps.Equal(got, want) {
					t.Errorf("records:\n got %v\nwant %v", got, want)
				}
			})
		}
	}
}
