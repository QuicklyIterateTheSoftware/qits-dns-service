package names_test

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/names"
	"qits.wohlben.eu/qits-dns-service/internal/projection"
	"qits.wohlben.eu/qits-dns-service/internal/testkit"
	"qits.wohlben.eu/qits-eventstream-golib"
	"qits.wohlben.eu/qits-integrations-golib/db"
)

func TestMain(m *testing.M) { testkit.Main(m) }

// source is a name source whose answer a test changes.
type source struct {
	*httptest.Server
	handle atomic.Pointer[http.HandlerFunc]
}

func newSource(t *testing.T) *source {
	s := &source{}
	s.Server = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { (*s.handle.Load())(w, r) }))
	t.Cleanup(s.Close)
	return s
}

func (s *source) answers(status int, body string) {
	s.does(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
}

func (s *source) does(h http.HandlerFunc) { s.handle.Store(&h) }

func event(t *testing.T, p *projection.Projection, id, name, payload string) {
	t.Helper()
	f := eventstream.Frame{ID: id, Name: name, OccurredAt: time.Now(), Payload: payload}
	for _, l := range p.Listeners() {
		for _, n := range l.Names {
			if n == name {
				if err := l.Handle(context.Background(), nil, f); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
}

func reader(pool *db.Pool, base func(string) string) *names.Reader {
	return &names.Reader{Projection: &projection.Projection{DB: pool, Log: testkit.Logger()}, Domain: "wohlben.eu", Environment: "dev",
		Timeout: 500 * time.Millisecond, Base: base, Log: testkit.Logger()}
}

// given is what is stored of the project's first source.
func given(t *testing.T, r *names.Reader) (string, projection.SourceState) {
	t.Helper()
	all, err := r.Projection.Sources(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, n := range all[0].Sources[0].Names {
		out = append(out, n.Name)
	}
	return strings.Join(out, " "), all[0].Sources[0]
}

const (
	created = `{"projectId":"p1","slug":"acme","supportsEnvironments":false,"names":[{"application":"src","path":"/src/names"}]}`
	two     = `{"project":"acme","names":[{"name":"a","exposure":"private","target":{"service":"dev-a"}},{"name":"b","exposure":"private","target":{"service":"dev-b"}}]}`
	just    = `{"project":"acme","names":[{"name":"b","exposure":"private","target":{"service":"dev-b"}}]}`
)

// Only a valid 200 changes the names. Whatever else a source does, its last
// list stays, for the next start of the service too, and the read ends in time.
func TestOnlyAValidListChangesTheNames(t *testing.T) {
	pool, src := testkit.Database(t), newSource(t)
	base := func(string) string { return src.URL }
	r := reader(pool, base)
	event(t, r.Projection, "1", "ProjectCreated", created)
	src.does(func(w http.ResponseWriter, q *http.Request) {
		if q.URL.Path != "/src/names" || q.URL.Query().Get("project") != "acme" || q.Header.Get("Authorization") != "" || q.Method != "GET" {
			t.Errorf("asked %s %s, %v", q.Method, q.URL, q.Header)
		}
		_, _ = w.Write([]byte(two))
	})
	if !r.Pass(t.Context()) {
		t.Fatal("the pass failed")
	}
	if got, _ := given(t, r); got != "a b" {
		t.Fatal(got)
	}
	other := newSource(t)
	other.answers(200, just)
	for what, h := range map[string]http.HandlerFunc{
		"503":        func(w http.ResponseWriter, _ *http.Request) { http.Error(w, `{"code":"unavailable"}`, 503) },
		"404":        func(w http.ResponseWriter, _ *http.Request) { http.Error(w, `{"code":"unknown-project"}`, 404) },
		"401":        func(w http.ResponseWriter, _ *http.Request) { http.Error(w, just, 401) },
		"a 203":      func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(203); _, _ = w.Write([]byte(just)) },
		"a redirect": func(w http.ResponseWriter, q *http.Request) { http.Redirect(w, q, other.URL, 302) },
		"no list":    func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("ok")) },
		"cut short": func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Content-Length", "9999")
			_, _ = w.Write([]byte(just))
		},
		"never ends": func(w http.ResponseWriter, q *http.Request) {
			w.WriteHeader(200)
			w.(http.Flusher).Flush()
			<-q.Context().Done()
		},
		"hangs":    func(_ http.ResponseWriter, q *http.Request) { <-q.Context().Done() },
		"hangs up": func(http.ResponseWriter, *http.Request) { panic(http.ErrAbortHandler) },
		"endless white": func(w http.ResponseWriter, _ *http.Request) {
			_, _ = w.Write([]byte(just + strings.Repeat(" ", names.MaxBody)))
		},
	} {
		src.does(h)
		start := time.Now()
		if r.Pass(t.Context()) {
			t.Errorf("%s: the pass is good", what)
		}
		if took := time.Since(start); took > 3*time.Second {
			t.Errorf("%s: took %s", what, took)
		}
		if got, s := given(t, r); got != "a b" || s.Error == "" || !s.TriedAt.After(s.ReadAt) {
			t.Errorf("%s: %q %+v", what, got, s)
		}
	}
	// The next start: nothing is in memory, the source is still away.
	r = reader(pool, base)
	src.answers(503, "")
	r.Pass(t.Context())
	if got, _ := given(t, r); got != "a b" {
		t.Fatalf("after a restart: %q", got)
	}
	// A list without a name removes it, and an empty one removes all.
	src.answers(200, just)
	r.Pass(t.Context())
	if got, s := given(t, r); got != "b" || s.Error != "" {
		t.Fatalf("shorter: %q %+v", got, s)
	}
	src.answers(200, `{"project":"acme","names":[]}`)
	r.Pass(t.Context())
	if got, s := given(t, r); got != "" || s.Names == nil {
		t.Fatalf("empty: %q %+v", got, s)
	}
	// Every name that was ever given is known as such.
	var ever string
	if err := pool.QueryRow(t.Context(), "select string_agg(name, ' ' order by name) from dns_given_name").Scan(&ever); err != nil || ever != "a.acme b.acme" {
		t.Fatal(ever, err)
	}
}

// Of two tasks that read at once, the one that asked later wins.
func TestAnOlderListDoesNotReplaceANewerOne(t *testing.T) {
	r := reader(testkit.Database(t), nil)
	event(t, r.Projection, "1", "ProjectCreated", created)
	store := func(at time.Time, body string, given ...string) {
		list, err := names.Parse([]byte(body), "acme")
		if err != nil {
			t.Fatal(err)
		}
		if err := r.Projection.StoreAttempt(t.Context(), projection.Attempt{Project: "acme", Source: projection.Source{Application: "src", Path: "/src/names"}, Asked: at, Names: list, Given: given}); err != nil {
			t.Fatal(err)
		}
	}
	now := time.Now()
	store(now, just, "b.acme")
	store(now.Add(-time.Second), two, "a.acme", "b.acme")
	if got, _ := given(t, r); got != "b" {
		t.Fatal(got)
	}
	var ever int
	if err := r.Projection.DB.QueryRow(t.Context(), "select count(*) from dns_given_name").Scan(&ever); err != nil || ever != 1 {
		t.Fatalf("a list that was not taken counts as given: %d, %v", ever, err)
	}
}

// One source that hangs holds up neither another's names nor the loop, and an
// event is a reason to read at once.
func TestTheLoopReadsOnAnEventAndASlowSourceHoldsUpNoOther(t *testing.T) {
	pool, slow, good := testkit.Database(t), newSource(t), newSource(t)
	slow.does(func(_ http.ResponseWriter, q *http.Request) { <-q.Context().Done() })
	good.answers(200, `{"project":"acme","names":[]}`)
	r := reader(pool, func(app string) string {
		if app == "slow" {
			return slow.URL
		}
		return good.URL
	})
	r.Interval = time.Hour
	r.Projection.Changed = r.Poke
	stored := make(chan struct{}, 100)
	r.Changed = func() { stored <- struct{}{} }
	ctx, stop := context.WithCancel(t.Context())
	defer stop()
	go r.Run(ctx)
	event(t, r.Projection, "1", "ProjectCreated", `{"projectId":"p1","slug":"acme","names":[{"application":"good","path":"/n"},{"application":"slow","path":"/n"}]}`)
	wait := func(want string) {
		t.Helper()
		for deadline := time.After(20 * time.Second); ; {
			if all, err := r.Projection.Sources(ctx); err == nil && len(all) == 1 {
				if got, _ := given(t, r); got == want && all[0].Sources[0].Names != nil {
					return
				}
			}
			select {
			case <-stored:
			case <-time.After(50 * time.Millisecond):
			case <-deadline:
				t.Fatalf("never %q", want)
			}
		}
	}
	wait("")
	good.answers(200, two)
	event(t, r.Projection, "2", "DeploymentActive", `{"applicationName":"a","environmentName":"dev","browserHost":"a","endpoints":[]}`)
	wait("a b")
}

// The sources come from the newest event that names them. One that does not
// say leaves the known ones; [] states none.
func TestTheSourcesOfAProject(t *testing.T) {
	p := &projection.Projection{DB: testkit.Database(t), Log: testkit.Logger()}
	n := 0
	want := func(what, payload, name, want string) {
		t.Helper()
		n++
		event(t, p, fmt.Sprintf("%03d", n), name, payload)
		all, err := p.Sources(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		got := "gone"
		for _, x := range all {
			got = "unknown"
			if x.Known {
				got = ""
			}
			for _, s := range x.Sources {
				got += s.Application + s.Path + " "
			}
		}
		if got != want {
			t.Fatalf("%s: %q, want %q", what, got, want)
		}
	}
	head := `{"projectId":"p1","slug":"acme"`
	want("an old event", head+`}`, "ProjectCreated", "unknown")
	want("null", head+`,"names":null}`, "ProjectChanged", "unknown")
	want("two", head+`,"names":[{"application":"b","path":"/b"},{"application":"a","path":"/a"}]}`, "ProjectChanged", "b/b a/a ")
	want("absent", head+`}`, "ProjectChanged", "b/b a/a ")
	want("null after", head+`,"names":null}`, "ProjectChanged", "b/b a/a ")
	want("another type", head+`,"names":"x"}`, "ProjectChanged", "b/b a/a ")
	want("no application", head+`,"names":[{"path":"/b"}]}`, "ProjectChanged", "b/b a/a ")
	want("no path", head+`,"names":[{"application":"a","path":"http://x/"}]}`, "ProjectChanged", "b/b a/a ")
	want("a NUL", head+`,"names":[{"application":"a","path":"/\u0000"}]}`, "ProjectChanged", "b/b a/a ")
	want("none", head+`,"names":[]}`, "ProjectChanged", "")
	want("one", head+`,"names":[{"application":"a","path":"/a"}]}`, "ProjectChanged", "a/a ")
	want("deleted", head+`}`, "ProjectDeleted", "gone")
	want("made again", `{"projectId":"p2","slug":"acme"}`, "ProjectCreated", "unknown")
}
