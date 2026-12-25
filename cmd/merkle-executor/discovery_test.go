package main

import (
	"bytes"
	"context"
	"math/big"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/go-errors/errors"
	"github.com/go-logr/logr"
	"github.com/go-logr/logr/funcr"

	"github.com/symbioticfi/merkle-executor/internal/observability"
	executor "github.com/symbioticfi/merkle-executor/sdk/bindings/recipeexecutor"
	"github.com/symbioticfi/merkle-executor/sdk/keeper"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

type discoveryReader struct {
	t                       *testing.T
	head                    *types.Header
	headers, calls, batches int
	mode                    string
}

func (r *discoveryReader) HeaderByNumber(ctx context.Context, b *big.Int) (*types.Header, error) {
	r.headers++
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if r.headers == 1 {
		switch r.mode {
		case "null head":
			return nil, nil
		case "negative head":
			return &types.Header{Number: big.NewInt(-1)}, nil
		case "overflow head":
			return &types.Header{Number: new(big.Int).Lsh(big.NewInt(1), 65)}, nil
		}
	}
	if b != nil && b.Uint64() != 12 {
		r.t.Fatal("closing unpinned header")
	}
	if r.headers > 1 {
		h := types.CopyHeader(r.head)
		switch r.mode {
		case "reorg":
			h.Extra = []byte("reorg")
		case "wrong closing height":
			h.Number = big.NewInt(13)
		case "closing error":
			return nil, errors.New("rpc private")
		}
		return h, nil
	}
	return r.head, nil
}
func (r *discoveryReader) CallContract(ctx context.Context, m ethereum.CallMsg, b *big.Int) ([]byte, error) {
	r.calls++
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if b == nil || b.Uint64() != 12 || m.To == nil || m.From != (common.Address{}) {
		r.t.Fatal("account discovery changed context")
	}
	if r.mode == "member" {
		return nil, errors.New("private RPC")
	}
	if r.mode == "malformed" {
		return []byte{1}, nil
	}
	binding := executor.NewRecipeExecutor()
	if bytes.Equal(m.Data, binding.PackCaller()) {
		caller := common.HexToAddress("0xabcd")
		switch r.mode {
		case "zero caller":
			caller = common.Address{}
		case "different callers":
			caller = *m.To
		case "one switched off":
			if *m.To == common.HexToAddress("0x01") {
				caller = common.Address{}
			}
		case "malformed caller":
			return []byte{1}, nil
		case "caller member":
			return nil, errors.New("private RPC")
		}
		return binding.GetABI().Methods["caller"].Outputs.Pack(caller)
	}
	if !bytes.Equal(m.Data, binding.PackAccount()) {
		r.t.Fatal("unexpected getter")
	}
	account := common.BigToAddress(new(big.Int).Add(m.To.Big(), big.NewInt(0x700)))
	if r.mode == "zero account" {
		account = common.Address{}
	}
	return executor.NewRecipeExecutor().GetABI().Methods["account"].Outputs.Pack(account)
}
func (r *discoveryReader) FilterLogs(context.Context, ethereum.FilterQuery) ([]types.Log, error) {
	r.t.Fatal("unexpected logs")
	return nil, nil
}

type discoveryBatch struct{ *discoveryReader }

func (r discoveryBatch) BatchRead(ctx context.Context, qs []protocolio.ReadRequest) ([]protocolio.ReadResult, error) {
	r.batches++
	if len(qs) > 256 {
		r.t.Fatal("unbounded group")
	}
	if r.mode == "transport" {
		return nil, errors.New("private transport")
	}
	if r.mode == "shape" {
		return nil, nil
	}
	results := make([]protocolio.ReadResult, len(qs))
	for i, q := range qs {
		if q.Kind != protocolio.ReadCall || !q.MulticallSafe {
			r.t.Fatal("account getter lost aggregation")
		}
		results[i].Data, results[i].Err = r.CallContract(ctx, q.Call, q.Block)
	}
	return results, nil
}
func TestStartupAccountsAreAtomicDeduplicatedAndCanonicallyClosed(t *testing.T) {
	for _, mode := range []string{"valid", "one switched off", "chunked", "empty list", "zero executor", "null head", "negative head", "overflow head", "member", "malformed", "zero account", "zero caller", "different callers", "malformed caller", "caller member", "reorg", "wrong closing height", "closing error", "transport", "shape", "canceled"} {
		t.Run(mode, func(t *testing.T) {
			r := &discoveryReader{t: t, head: &types.Header{Number: big.NewInt(12)}, mode: mode}
			targets := []common.Address{common.HexToAddress("0x01"), common.HexToAddress("0x02"), common.HexToAddress("0x01")}
			want := 2
			if mode == "empty list" {
				targets = nil
			}
			if mode == "zero executor" {
				targets[1] = common.Address{}
			}
			if mode == "chunked" {
				targets = nil
				for i := range 257 {
					targets = append(targets, common.BigToAddress(big.NewInt(int64(i+1))))
				}
				want = 257
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if mode == "canceled" {
				cancel()
			}
			caller, err := discoverSender(ctx, discoveryBatch{r}, targets)
			if mode == "valid" || mode == "one switched off" || mode == "chunked" {
				if err != nil || r.calls != 2*want || r.headers != 2 || r.batches != (2*want+255)/256 || caller != common.HexToAddress("0xabcd") {
					t.Fatalf("discovery caller%v calls%d headers%d batches%d: %v", caller, r.calls, r.headers, r.batches, err)
				}
			} else if err == nil || caller != (common.Address{}) {
				t.Fatalf("partial or invalid discovery escaped: %v %v", caller, err)
			}
			if (mode == "transport" || mode == "shape") && r.calls != 0 {
				t.Fatal("batch failure retried")
			}
		})
	}
}
func TestStartupAccountsSingleReaderKeepsSamePin(t *testing.T) {
	r := &discoveryReader{t: t, head: &types.Header{Number: big.NewInt(12)}}
	caller, err := discoverSender(t.Context(), r, []common.Address{common.HexToAddress("0x01")})
	if err != nil || r.calls != 2 || r.headers != 2 || caller != common.HexToAddress("0xabcd") {
		t.Fatal(caller, err)
	}
}

// chainOf answers what the directory would find, and can go down.
type chainOf struct {
	found []recipes.Found
	down  bool
	reads int
}

func (c *chainOf) discover(context.Context) ([]recipes.Found, error) {
	c.reads++
	if c.down {
		return nil, errors.New("node is down")
	}
	return c.found, nil
}

func testAutomations(chain *chainOf, records *[]string, listed ...common.Address) *automations {
	a := &automations{
		discover: chain.discover, interval: time.Minute, listed: map[common.Address]bool{},
		log: funcr.New(func(_, message string) { *records = append(*records, message) }, funcr.Options{}),
		strategy: func(found recipes.Found) (keeper.Strategy, error) {
			return keeper.Strategy{Config: keeper.Config{Name: found.Target.Hex(), Executor: found.Target.Hex(), Account: found.Account.Hex()}}, nil
		},
	}
	for _, target := range listed {
		a.listed[target] = true
	}
	return a
}

func namesOf(strategies []keeper.Strategy) []string {
	names := []string{}
	for _, strategy := range strategies {
		names = append(names, strategy.Config.Name)
	}
	return names
}

func TestAutomationsRunWhatIsListedAndWhatIsLetIn(t *testing.T) {
	account, other := common.Address{9}, common.Address{8}
	target := func(i byte) common.Address { return common.Address{19: i} }
	var records []string
	chain := &chainOf{found: []recipes.Found{
		{Target: target(1), Account: account, State: recipes.Off},
		{Target: target(2), Account: account, Caller: other, State: recipes.Refused, Reason: recipes.ReasonApproval},
		{Target: target(3), Account: account, Caller: other, State: recipes.Runs},
		{Target: target(4), Account: account, Caller: other, State: recipes.Refused, Reason: recipes.ReasonGrants},
		{Target: target(5), Account: account, Caller: other, State: recipes.Foreign},
		{Target: target(6), Account: account, State: recipes.Off},
	}}
	a := testAutomations(chain, &records, target(1), target(2))
	strategies, err := a.read(t.Context())
	// A listed one is run as before, whatever is missing: its error says what.
	if err != nil || !slices.Equal(namesOf(strategies), []string{target(2).Hex(), target(3).Hex()}) {
		t.Fatal(namesOf(strategies), err)
	}
	if strategies[1].Caller != other {
		t.Fatal("lost who starts it")
	}
}

func TestAutomationsFollowTheChainWithoutARestart(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var records []string
		first := recipes.Found{Target: common.Address{1}, Account: common.Address{9}, Caller: common.Address{7}, State: recipes.Runs}
		second := recipes.Found{Target: common.Address{2}, Account: common.Address{9}, Caller: common.Address{8}, State: recipes.Runs}
		chain := &chainOf{found: []recipes.Found{first}}
		a := testAutomations(chain, &records)
		strategies, err := a.read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		k := &keeper.Keeper{Strategies: strategies}
		a.refresh(t.Context(), k)
		if chain.reads != 1 {
			t.Fatal("read again at once")
		}
		chain.found = []recipes.Found{first, second}
		time.Sleep(time.Minute)
		a.refresh(t.Context(), k)
		if !slices.Equal(namesOf(k.Strategies), []string{first.Target.Hex(), second.Target.Hex()}) {
			t.Fatal("a new one needs a restart", namesOf(k.Strategies))
		}
		first.State, first.Caller = recipes.Off, common.Address{}
		chain.found = []recipes.Found{first, second}
		time.Sleep(time.Minute)
		a.refresh(t.Context(), k)
		if !slices.Equal(namesOf(k.Strategies), []string{second.Target.Hex()}) {
			t.Fatal("one that was switched off still runs", namesOf(k.Strategies))
		}
		if len(records) != 3 {
			t.Fatalf("each change is said once: %v", records)
		}
	})
}

func TestAutomationsGoOnWhileTheNodeIsDown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var records []string
		chain := &chainOf{found: []recipes.Found{{Target: common.Address{1}, Caller: common.Address{7}, State: recipes.Runs}}}
		a := testAutomations(chain, &records)
		strategies, err := a.read(t.Context())
		if err != nil {
			t.Fatal(err)
		}
		readAt := time.Now()
		k := &keeper.Keeper{Strategies: strategies}
		chain.down, records = true, nil
		for range 3 {
			time.Sleep(time.Minute)
			a.refresh(t.Context(), k)
		}
		if len(k.Strategies) != 1 || chain.reads != 4 {
			t.Fatalf("strategies %v, reads %d", namesOf(k.Strategies), chain.reads)
		}
		if len(records) != 3 || !strings.Contains(records[2], readAt.UTC().Format(time.RFC3339)) {
			t.Fatalf("doesn't say how old the list is: %v", records)
		}
	})
}

func TestReadinessIsNotOneAutomationsBusiness(t *testing.T) {
	for _, tc := range []struct {
		name  string
		err   error
		ready bool
	}{
		{"one of them", &keeper.StrategyError{Name: "one", Err: errors.New("reverts")}, true},
		{"the network", errors.New("no answer"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			metrics := observability.NewMetrics()
			k := &keeper.Keeper{Mode: "simulate", Log: logr.Discard(), OperationTimeout: time.Second, Planner: failingPlanner{err: tc.err},
				Strategies: []keeper.Strategy{{Config: keeper.Config{Name: "one", Executor: common.Address{1}.Hex(), Account: common.Address{2}.Hex()}}}}
			ctx, cancel := context.WithTimeout(t.Context(), 200*time.Millisecond)
			defer cancel()
			if err := pollKeeper(ctx, k, nil, metrics, nil); err != nil {
				t.Fatal(err)
			}
			answer := httptest.NewRecorder()
			metrics.Server("", nil).Handler.ServeHTTP(answer, httptest.NewRequest(http.MethodGet, "/readyz", nil))
			if (answer.Code == http.StatusOK) != tc.ready {
				t.Fatalf("/readyz answers %d", answer.Code)
			}
		})
	}
}

type failingPlanner struct {
	*keeper.Planner
	err error
}

func (p failingPlanner) PrepareExecution(context.Context, []keeper.Strategy) (keeper.ExecutionPlan, error) {
	return keeper.ExecutionPlan{}, p.err
}
