// Package nodescontrol is qits-dns-service's read-only client of nodes-control
// (qits-5344): it lists managed swarm services and shared networks so qits-dns
// can resolve services across swarms by their live VIPs.
package nodescontrol

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"qits.wohlben.eu/qits-integrations-golib/httpx"
)

// callTimeout bounds one request to nodes-control so a slow or unreachable
// nodes-control never stalls Engine.Reload.
const callTimeout = 3 * time.Second

// Client calls nodes-control's read-only service and share endpoints.
type Client struct {
	// BaseURL is nodes-control's origin, e.g. https://nodes.<domain>.
	BaseURL string
	// HTTP executes requests and attaches the service's bearer token.
	HTTP *http.Client
}

// New builds a Client for base using tokens. When alias is non-empty (e.g.
// "<env>-nodes-control:443"), the transport dials alias first when connecting
// to base's host while still verifying TLS for base's hostname, falling back
// to normal DNS resolution if the alias is unreachable. This avoids a circular
// DNS dependency on qits-dns itself during cold boot or restarts.
func New(base, alias string, tokens httpx.TokenSource) *Client {
	base = strings.TrimRight(base, "/")
	transport := http.DefaultTransport.(*http.Transport).Clone()
	if u, err := url.Parse(base); err == nil && alias != "" {
		dialer := &net.Dialer{Timeout: 2 * time.Second, KeepAlive: 30 * time.Second}
		own := u.Host
		if u.Port() == "" {
			if u.Scheme == "http" {
				own = net.JoinHostPort(u.Hostname(), "80")
			} else {
				own = net.JoinHostPort(u.Hostname(), "443")
			}
		}
		transport.Proxy = nil // private network
		transport.DialContext = func(ctx context.Context, network, address string) (net.Conn, error) {
			if address == own {
				if c, err := dialer.DialContext(ctx, network, alias); err == nil {
					return c, nil
				}
			}
			return dialer.DialContext(ctx, network, address)
		}
	}
	t := &httpx.Transport{Base: transport, Tokens: tokens, AllowedHosts: []string{base}}
	return &Client{BaseURL: base, HTTP: &http.Client{Transport: t, Timeout: callTimeout}}
}

// Service is the subset of a nodes-control service record qits-dns reads.
type Service struct {
	ID          string    `json:"id"`
	Swarm       string    `json:"swarm"`
	Name        *string   `json:"name"`
	Wanted      string    `json:"wanted"`
	State       string    `json:"state"`
	RequestedAt time.Time `json:"requestedAt"`
	Live        *Live     `json:"live"`
}

// Live is the last observed live state of a swarm service.
type Live struct {
	// Labels are those that begin with qits.platform.deployments.
	Labels    map[string]string `json:"labels"`
	Networks  []LiveNetwork     `json:"networks"`
	UpdatedAt time.Time         `json:"updatedAt"`
}

// NameWaitsLabel is "true" on a copy that qits-deployments has started on
// another node and not yet tested: its name still belongs to the old copy
// (qits-5938).
const NameWaitsLabel = "qits.platform.deployments.name-waits"

// NameWaits says whether the copy waits for its name.
func (s Service) NameWaits() bool {
	return s.Live != nil && s.Live.Labels[NameWaitsLabel] == "true"
}

// LiveNetwork is one network attachment and its virtual IP on the swarm.
type LiveNetwork struct {
	Name    string `json:"name"`
	Address string `json:"address"`
}

// Share is a shared swarm network reported by GET /nodes/api/shares.
type Share struct {
	Network string  `json:"network"`
	Subnet  *string `json:"subnet"`
	State   *string `json:"state"`
}

// Problem is a non-200 response from nodes-control.
type Problem struct {
	Status  int
	Code    string
	Message string
}

func (p *Problem) Error() string {
	if p.Message != "" {
		return fmt.Sprintf("nodes-control answered %d %s: %s", p.Status, p.Code, p.Message)
	}
	if p.Code != "" {
		return fmt.Sprintf("nodes-control answered %d %s", p.Status, p.Code)
	}
	return fmt.Sprintf("nodes-control answered %d", p.Status)
}

// ListServices fetches GET /nodes/api/services across all swarms.
func (c *Client) ListServices(ctx context.Context) ([]Service, error) {
	var out []Service
	if err := c.do(ctx, "/nodes/api/services", &out); err != nil {
		return nil, err
	}
	return out, nil
}

// ListShares fetches GET /nodes/api/shares.
func (c *Client) ListShares(ctx context.Context) ([]Share, error) {
	var out struct {
		Shares []Share `json:"shares"`
	}
	if err := c.do(ctx, "/nodes/api/shares", &out); err != nil {
		return nil, err
	}
	return out.Shares, nil
}

func (c *Client) do(ctx context.Context, path string, out any) error {
	ctx, cancel := context.WithTimeout(ctx, callTimeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.BaseURL+path, nil)
	if err != nil {
		return err
	}
	req.Header.Set("Accept", "application/json")
	res, err := c.HTTP.Do(req)
	if err != nil {
		return fmt.Errorf("nodes-control %s: %w", path, err)
	}
	defer res.Body.Close()
	raw, err := io.ReadAll(io.LimitReader(res.Body, 16<<20))
	if err != nil {
		return fmt.Errorf("reading nodes-control %s: %w", path, err)
	}
	if res.StatusCode != http.StatusOK {
		p := &Problem{Status: res.StatusCode}
		var said struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		}
		if json.Unmarshal(raw, &said) == nil {
			p.Code, p.Message = said.Code, said.Message
		}
		return p
	}
	if err := json.Unmarshal(raw, out); err != nil {
		return fmt.Errorf("decoding nodes-control %s: %w", path, err)
	}
	return nil
}
