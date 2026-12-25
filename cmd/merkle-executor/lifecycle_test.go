package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/go-logr/logr"
	"github.com/symbioticfi/merkle-executor/internal/observability"
	executor "github.com/symbioticfi/merkle-executor/sdk/bindings/recipeexecutor"
	"github.com/symbioticfi/merkle-executor/sdk/keeper"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
	"github.com/symbioticfi/merkle-executor/sdk/transaction"
)

func TestProcessExitReportsCommandFailure(t *testing.T) {
	var stderr bytes.Buffer
	if code := execute([]string{"version"}, &stderr); code != 0 || stderr.Len() != 0 {
		t.Fatalf("version: exit=%d stderr=%s", code, &stderr)
	}
	if code := execute([]string{"run", "--config", t.TempDir() + "/absent.yaml"}, &stderr); code != 1 || !strings.Contains(stderr.String(), "open") {
		t.Fatalf("missing config: exit=%d stderr=%s", code, &stderr)
	}
}

func TestStartupRejectsWrongChainAndMissingDiscovery(t *testing.T) {
	for _, tc := range []struct {
		name, chain, want string
		base              bool
	}{
		{name: "wrong chain", chain: "0x1", want: "chain identity mismatch"},
		{name: "missing head", chain: "0x7a69", want: "pin executor discovery failed"},
		{name: "Base endpoint serves Ethereum", chain: "0x1", want: "connect to Base RPC for 3F claims", base: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				var req struct {
					ID     int
					Method string
				}
				if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
					t.Error(err)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				reply := map[string]any{"jsonrpc": "2.0", "id": req.ID}
				if req.Method == "eth_chainId" {
					reply["result"] = tc.chain
				} else {
					reply["error"] = map[string]any{"code": -32000, "message": "head unavailable"}
				}
				_ = json.NewEncoder(w).Encode(reply)
			}))
			defer server.Close()
			cfg := testCLIConfig("")
			cfg.Chain.RPCURL = server.URL
			if tc.base {
				cfg.Chain.ChainID = 1
				cfg.Chain.BaseRPCURL = server.URL
			}
			out, err := executeCLI(t, "plan", "--config", writeCLIConfig(t, t.TempDir(), cfg))
			if err == nil || !strings.Contains(err.Error(), tc.want) || out != "" {
				t.Fatalf("out=%q err=%v", out, err)
			}
		})
	}
}

func TestPlanAndProviderStartupRejectIncompleteInputs(t *testing.T) {
	var out bytes.Buffer
	if err := (&environment{}).writePlan(&out, keeper.ExecutionPlan{}); err == nil || !strings.Contains(err.Error(), "empty executor batch") || out.Len() != 0 {
		t.Fatalf("invalid plan: %q %v", &out, err)
	}
	ps, err := strategyProviders(provider.Deps{}, nil, nil)
	if err == nil || !strings.Contains(err.Error(), "cowswap") || len(ps) != 0 {
		t.Fatalf("missing chain: %v, %v", ps, err)
	}
}

type pendingPlanner struct {
	*keeper.Planner
	batch keeper.ExecutionPlan
}

func (p pendingPlanner) PrepareExecution(context.Context, []keeper.Strategy) (keeper.ExecutionPlan, error) {
	return p.batch, nil
}

type pendingSender struct {
	requests int
	onSubmit func()
}

func (s *pendingSender) Submit(context.Context, transaction.ExecutionRequest) error {
	s.requests++
	if s.onSubmit != nil {
		s.onSubmit()
	}
	return nil
}
func (s *pendingSender) Busy() bool                                               { return s.requests != 0 }
func (*pendingSender) Poll(context.Context) (*transaction.ExecutionResult, error) { return nil, nil }

func TestPendingOwnerSurvivesHostShutdown(t *testing.T) {
	for _, reason := range []string{"cancel", "listener"} {
		t.Run(reason, func(t *testing.T) {
			caller, target, account := common.Address{1}, common.Address{2}, common.Address{3}
			plan := keeper.Plan{
				Snapshot: provider.Snapshot{Caller: caller, Executor: target, Account: account, ChainID: big.NewInt(1)},
				Recipe:   recipes.Snapshot{Caller: caller, Executor: target, Account: account},
				Calldata: executor.NewRecipeExecutor().PackExecute(nil, nil, nil, nil),
			}
			strategy := keeper.Strategy{Config: keeper.Config{Name: "claim", Executor: target.Hex(), Account: account.Hex()}}
			sender := new(pendingSender)
			batch := keeper.ExecutionPlan{To: target, Members: []keeper.PlanMember{{Name: "claim", Plan: plan}}}
			k := &keeper.Keeper{
				Mode: "send", Log: logr.Discard(), Sender: sender, Planner: pendingPlanner{batch: batch},
				Strategies: []keeper.Strategy{strategy}, OperationTimeout: time.Second,
			}
			ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
			defer cancel()
			failures := make(chan error, 1)
			var cause error
			if reason == "listener" {
				listener, err := net.Listen("tcp", "127.0.0.1:0")
				if err != nil {
					t.Fatal(err)
				}
				if err := listener.Close(); err != nil {
					t.Fatal(err)
				}
				serveMetrics(observability.NewMetrics().Server("", nil), listener, failures)
			} else {
				sender.onSubmit = cancel
				cause = context.Canceled
			}
			err := pollKeeper(ctx, k, nil, observability.NewMetrics(), failures)
			if err == nil || !strings.Contains(err.Error(), "pending work") || !k.Pending() || sender.requests != 1 {
				t.Fatalf("requests=%d pending=%t err=%v", sender.requests, k.Pending(), err)
			}
			if cause != nil && !errors.Is(err, cause) || reason == "listener" && !strings.Contains(err.Error(), "observability server failed") {
				t.Fatal(err)
			}
		})
	}
}
