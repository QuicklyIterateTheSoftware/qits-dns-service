package contracts_test

import (
	"context"
	"fmt"
	"strings"
	"testing"

	nodescontrolgm "qits.wohlben.eu/qits-dns-service/internal/contracts/foreign/nodescontrol"
	"qits.wohlben.eu/qits-dns-service/internal/nodescontrol"
	"qits.wohlben.eu/qits-integrations-golib/contracts"
)

type stateBearer string

func (b stateBearer) Token(context.Context) (string, error) {
	return strings.TrimPrefix(string(b), "Bearer "), nil
}

// nodesControlPact covers qits-dns-service's read-only calls to nodes-control
// (GET /nodes/api/services and GET /nodes/api/shares) for cross-swarm VIP
// resolution (qits-5344).
func nodesControlPact(t *testing.T) contracts.ConsumerPact {
	gm := contracts.MustReadGoldenMasters(t, nodescontrolgm.FS, "nodes-control-goservice")
	reload := contracts.OnSchedule("engine.Engine.Reload")
	return gm.Pact(t, "qits-dns-service", nil,
		contracts.GoldenRow{
			Trigger:        reload,
			State:          "a service that was taken over, asked by an admin",
			OperationID:    "listServices",
			Variant:        "a service that was taken over, asked by an admin",
			Client:         "internal/nodescontrol.Client.do",
			RequestHeaders: map[string]string{"Authorization": "{authorization}"},
			Consumes: []string{
				"[].id",
				"[].swarm",
				"[].name",
				"[].wanted",
				"[].state",
				"[].requestedAt",
				"[].live.labels",
				"[].live.networks[].name",
				"[].live.networks[].address",
				"[].live.updatedAt",
			},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := nodescontrol.New(base, "", stateBearer(op.Params["authorization"]))
				got, err := c.ListServices(ctx)
				if err != nil {
					return err
				}
				if len(got) == 0 || got[0].Live == nil || len(got[0].Live.Networks) == 0 || got[0].Live.Networks[0].Address == "" || len(got[0].Live.Labels) == 0 {
					return fmt.Errorf("unexpected services: %+v", got)
				}
				return nil
			},
		},
		contracts.GoldenRow{
			Trigger:        reload,
			State:          "a healthy service in a swarm that is away, asked by an admin",
			OperationID:    "listServices",
			Variant:        "a healthy service in a swarm that is away, asked by an admin",
			Client:         "internal/nodescontrol.Client.do",
			RequestHeaders: map[string]string{"Authorization": "{authorization}"},
			Consumes: []string{
				"[].id",
				"[].swarm",
				"[].name",
				"[].wanted",
				"[].state",
				"[].requestedAt",
				"[].live.labels",
				"[].live.networks[].name",
				"[].live.networks[].address",
				"[].live.updatedAt",
			},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := nodescontrol.New(base, "", stateBearer(op.Params["authorization"]))
				got, err := c.ListServices(ctx)
				if err != nil {
					return err
				}
				if len(got) == 0 || got[0].Live == nil || len(got[0].Live.Networks) == 0 || got[0].Live.Networks[0].Address == "" || len(got[0].Live.Labels) == 0 {
					return fmt.Errorf("unexpected services: %+v", got)
				}
				return nil
			},
		},
		contracts.GoldenRow{
			Trigger:        reload,
			State:          "a shared network that a node uses, asked by an admin",
			OperationID:    "listShares",
			Variant:        "a shared network that a node uses, asked by an admin",
			Client:         "internal/nodescontrol.Client.do",
			RequestHeaders: map[string]string{"Authorization": "{authorization}"},
			Consumes: []string{
				"shares[].network",
				"shares[].subnet",
				"shares[].state",
			},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := nodescontrol.New(base, "", stateBearer(op.Params["authorization"]))
				got, err := c.ListShares(ctx)
				if err != nil {
					return err
				}
				if len(got) == 0 || got[0].Network == "" || got[0].Subnet == nil || *got[0].Subnet == "" {
					return fmt.Errorf("unexpected shares: %+v", got)
				}
				return nil
			},
		},
		contracts.GoldenRow{
			Trigger:        reload,
			State:          "no nodes, asked by an admin",
			OperationID:    "listShares",
			Variant:        "no nodes, asked by an admin",
			Client:         "internal/nodescontrol.Client.do",
			RequestHeaders: map[string]string{"Authorization": "{authorization}"},
			Consumes:       []string{"shares"},
			Call: func(ctx context.Context, base string, op contracts.Operation) error {
				c := nodescontrol.New(base, "", stateBearer(op.Params["authorization"]))
				got, err := c.ListShares(ctx)
				if err != nil {
					return err
				}
				if len(got) != 0 {
					return fmt.Errorf("expected no shares, got %+v", got)
				}
				return nil
			},
		},
	)
}
