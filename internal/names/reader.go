package names

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"sync"
	"time"

	"qits.wohlben.eu/qits-dns-service/internal/projection"
	"qits.wohlben.eu/qits-dns-service/internal/records"
	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// The default bounds of the reader.
const (
	// Interval is how often every source is read without an event.
	Interval = 3 * time.Minute
	// Timeout bounds one source's whole answer.
	Timeout = 10 * time.Second
	// firstRetry is the pause after a failed read; it doubles up to Interval.
	firstRetry = 15 * time.Second
	// parallel is how many sources are asked at a time.
	parallel = 8
)

// Reader reads every source of every project, on Poke and every Interval, and
// stores each valid list. It has a loop of its own: whatever a source does,
// the answers and the zone passes do not wait for it.
//
// A source is reached at its wire alias, http://<environment>-<application>:8080,
// as qits-egress is. Docker's embedded resolver answers the alias from the
// private network both services are on, so reading a source needs neither the
// public zone nor an answer, a certificate or a token of this platform: a
// wrong zone cannot keep qits-dns from the list that puts it right. The alias
// is in no certificate, and on a cold boot the deployer has none, so it is
// plain HTTP. Nothing secret is sent, and the alias is what the answers'
// service addresses already rest on.
type Reader struct {
	Projection *projection.Projection
	// Domain is the zone; Environment the prefix of a wire alias.
	Domain, Environment string
	Interval, Timeout   time.Duration
	// Base is where an application answers; its wire alias when nil.
	Base func(application string) string
	// Changed, when set, is told after every stored attempt.
	Changed func()
	Log     *slog.Logger

	once  sync.Once
	pokes chan struct{}
	http  *http.Client
	mu    sync.Mutex
	said  map[string]string
}

func (r *Reader) init() {
	r.once.Do(func() {
		r.pokes = make(chan struct{}, 1)
		r.said = map[string]string{}
		r.Interval = cmp.Or(r.Interval, Interval)
		r.Timeout = cmp.Or(r.Timeout, Timeout)
		if r.Log == nil {
			r.Log = slog.Default()
		}
		if r.Base == nil {
			r.Base = func(application string) string { return "http://" + r.Environment + "-" + application + ":8080" }
		}
		r.http = &http.Client{
			Transport: &httpx.Transport{Base: &http.Transport{
				// No proxy from the environment, and no idle connection to a
				// service that is replaced at any time.
				DialContext:            (&net.Dialer{Timeout: 3 * time.Second}).DialContext,
				DisableKeepAlives:      true,
				DisableCompression:     true,
				MaxResponseHeaderBytes: 64 << 10,
			}},
			Timeout:       r.Timeout,
			CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
		}
	})
}

// Poke asks for a read now: an event says that a source changed.
func (r *Reader) Poke() {
	r.init()
	select {
	case r.pokes <- struct{}{}:
	default:
	}
}

// Run reads at once, on every Poke and every Interval, until ctx ends. After
// a failure it asks again sooner.
func (r *Reader) Run(ctx context.Context) {
	r.init()
	retry := firstRetry
	for {
		pause := r.Interval
		if r.Pass(ctx) {
			retry = firstRetry
		} else {
			pause, retry = min(retry, r.Interval), min(2*retry, r.Interval)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(pause):
		case <-r.pokes:
			// Events come in bunches: a replay of the log, or a rename.
			select {
			case <-ctx.Done():
				return
			case <-time.After(time.Second):
			}
		}
	}
}

// Pass reads every source once and reports whether all of them gave a list.
func (r *Reader) Pass(ctx context.Context) bool {
	r.init()
	sources, err := r.Projection.Sources(ctx)
	if err != nil {
		r.Log.Warn("the name sources could not be read from the database", "error", err)
		return false
	}
	ok := true
	var mu sync.Mutex
	var wg sync.WaitGroup
	slots := make(chan struct{}, parallel)
	for _, p := range sources {
		for _, s := range p.Sources {
			if s.Held {
				continue
			}
			wg.Go(func() {
				slots <- struct{}{}
				defer func() { <-slots }()
				if !r.read(ctx, p.Project, s.Source) {
					mu.Lock()
					ok = false
					mu.Unlock()
				}
			})
		}
	}
	wg.Wait()
	if err := r.Projection.Forget(ctx); err != nil && ctx.Err() == nil {
		r.Log.Warn("the lists of former name sources could not be dropped", "error", err)
	}
	return ok
}

// errEmpty is why a valid list without one usable name is not taken from a
// source of the platform's own project.
var errEmpty = errors.New("it gave a list without a usable name, which is not taken for the platform's own project")

// read asks one source and stores what came of it.
func (r *Reader) read(ctx context.Context, project string, s projection.Source) bool {
	asked := time.Now().UTC()
	list, err := r.Ask(ctx, project, s)
	if ctx.Err() != nil {
		return false // stopping says nothing about the source
	}
	var given []string
	for _, n := range list {
		if name, refused := records.ZoneName(r.Domain, project, n); refused == "" {
			given = append(given, name)
		}
	}
	if err == nil && project == records.PlatformProject && len(given) == 0 {
		// Valid, and it would take every name of the platform away.
		err = errEmpty
	}
	key := project + " " + s.Application + " " + s.Path
	outcome := "read"
	if err != nil {
		outcome = err.Error()
	}
	r.mu.Lock()
	news := r.said[key] != outcome
	r.said[key] = outcome
	r.mu.Unlock()
	if news && err != nil {
		r.Log.Warn("a name source gave no valid list; its last one stays", "project", project, "application", s.Application, "path", s.Path, "error", err)
	} else if news {
		r.Log.Info("a name source gave its list", "project", project, "application", s.Application, "path", s.Path, "names", len(list))
	}
	stored := r.Projection.StoreAttempt(ctx, projection.Attempt{Project: project, Source: s, Asked: asked, Names: list, Given: given, Err: err})
	if stored != nil {
		r.Log.Warn("what a name source gave could not be stored; the last list stays", "project", project, "application", s.Application, "error", stored)
		return false
	}
	if r.Changed != nil {
		r.Changed()
	}
	return err == nil
}

// Ask asks one source for project's names. An error means that it gave no
// valid list.
func (r *Reader) Ask(ctx context.Context, project string, s projection.Source) (list []records.SourceName, err error) {
	r.init()
	defer func() {
		if p := recover(); p != nil { // a source must not stop the resolver
			list, err = nil, fmt.Errorf("reading the answer: %v", p)
		}
	}()
	if !application.MatchString(s.Application) {
		return nil, fmt.Errorf("%q is no application name", short(s.Application))
	}
	where, err := address(r.Base(s.Application), s.Path, project)
	if err != nil {
		return nil, err
	}
	return fetch(ctx, r.http, where, project)
}

var application = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)

// address is the URL that asks for project at a source's path. A query that
// is in the path stays.
func address(base, path, project string) (string, error) {
	u, err := url.ParseRequestURI(path)
	if err != nil || u.Host != "" || u.Scheme != "" || !strings.HasPrefix(path, "/") || strings.HasPrefix(path, "//") {
		return "", fmt.Errorf("%q is no absolute path", short(path))
	}
	q := u.Query()
	q.Set("project", project)
	u.RawQuery = q.Encode()
	return base + u.String(), nil
}

// fetch asks a source for project's names. Only a 200 with a whole, valid
// list is no error.
func fetch(ctx context.Context, client *http.Client, where, project string) ([]records.SourceName, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, where, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	res, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer res.Body.Close()
	body, err := io.ReadAll(io.LimitReader(res.Body, MaxBody+1))
	if res.StatusCode != http.StatusOK {
		var said struct{ Code, Message string }
		_ = json.Unmarshal(body, &said)
		return nil, errors.New(strings.TrimSpace(fmt.Sprintf("HTTP %d %s %s", res.StatusCode, short(said.Code), said.Message[:min(len(said.Message), 300)])))
	}
	if err != nil {
		return nil, fmt.Errorf("the answer was cut short: %w", err)
	}
	if len(body) > MaxBody {
		return nil, errors.New("the answer is larger than 1 MiB")
	}
	return Parse(body, project)
}
