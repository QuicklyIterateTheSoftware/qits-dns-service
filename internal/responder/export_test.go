package responder

import (
	"compress/gzip"
	"context"
	"io"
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
	for _, view := range []View{Overlay, Tunnel} {
		t.Run(string(view), func(t *testing.T) {
			want := map[string]int{}
			records := exported(t, func() {
				s := &Server{View: view, Addr: "127.0.0.1:0", Current: func() *Current { return current(true) },
					Upstreams: []string{silent.LocalAddr().String()}, Timeout: 100 * time.Millisecond, Log: telemetry.Logger("test")}
				if err := s.Listen(); err != nil {
					t.Fatal(err)
				}
				for network, addr := range map[string]string{"udp": s.UDPAddr(), "tcp": s.TCPAddr()} {
					names := []string{"ci.qits.wohlben.eu."}
					want["DNS query "+network]++
					if view == Tunnel {
						names = append(names, "example.org.") // forwarded to the silent upstream
						want["DNS query: SERVFAIL, the upstream did not answer "+network]++
					}
					for _, name := range names {
						q := new(dns.Msg)
						q.SetQuestion(name, dns.TypeA)
						if _, _, err := (&dns.Client{Net: network, Timeout: 5 * time.Second}).Exchange(q, addr); err != nil {
							t.Fatal(err)
						}
					}
					want["DNS socket stopped "+network]++
				}
				// The sockets go away under the servers.
				_ = s.udp.PacketConn.Close()
				_ = s.tcp.Listener.Close()
				s.serving.Wait()
			})
			got := map[string]int{}
			for _, r := range records {
				got[r.body+" "+r.attrs["network.transport"]]++
				if r.attrs["view"] != string(view) {
					t.Errorf("%s: view = %q, want %q", r.body, r.attrs["view"], view)
				}
			}
			for k, n := range want {
				if got[k] != n {
					t.Errorf("%d records %q, want %d", got[k], k, n)
				}
			}
			if len(got) != len(want) {
				t.Errorf("records %v, want %v", got, want)
			}
		})
	}
}
