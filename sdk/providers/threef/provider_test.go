package threef

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"math"
	"math/big"
	"os"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	account "github.com/symbioticfi/merkle-executor/sdk/bindings/recipecapability"
	request "github.com/symbioticfi/merkle-executor/sdk/bindings/threefrequest"
	factory "github.com/symbioticfi/merkle-executor/sdk/bindings/threefrequestsfactory"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

func fixture(t *testing.T) (provider.Snapshot, recipes.Recipe, *recipes.Tree) {
	t.Helper()
	return readFixture(t, "testdata/frontend-claim.json")
}

func readFixture(t *testing.T, path string) (provider.Snapshot, recipes.Recipe, *recipes.Tree) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	var v struct {
		Account common.Address
		ChainID int64
		Recipe  hexutil.Bytes
	}
	if err = json.Unmarshal(raw, &v); err != nil {
		t.Fatal(err)
	}
	tree, err := recipes.DecodeTree(raw)
	if err != nil {
		t.Fatal(err)
	}
	r, err := recipes.DecodeRecipe(v.Recipe)
	if err != nil {
		t.Fatal(err)
	}
	return provider.Snapshot{ChainID: big.NewInt(v.ChainID), BlockNumber: big.NewInt(12), Account: v.Account}, r, tree
}
func TestExactFrontendClaimPermission(t *testing.T) {
	s, r, tree := fixture(t)
	c, ok, err := derive(s, r, tree)
	if err != nil || !ok {
		t.Fatalf("frontend template rejected: %v", err)
	}
	expected, at := claimTemplate(s.Account, c.Factory)
	if at != c.Offset || !bytes.Equal(expected, c.Template) {
		t.Fatal("frontend and SDK template differ")
	}
	// Every fixed byte must stay fixed, and only the one request word is mutable.
	for i := range c.Template {
		changed := recipes.CloneTree(tree)
		changed.Leaves[0].DataMask[i] ^= 1
		actions, _ := recipes.ManagedActions(r, tree)
		action := actions[0]
		action.Leaf = changed.Leaves[0]
		_, _, matches := claimLayout(action, s.Account)
		if matches {
			t.Fatalf("wrong mutable byte %d", i)
		}
	}
}

type chainFixture struct {
	malformed                              []byte
	batchFailure                           []byte
	memberFailure                          []byte
	failedAddress                          common.Address
	allExist                               bool
	t                                      *testing.T
	account, factory                       common.Address
	count                                  uint64
	groups                                 []int
	owned                                  map[common.Address]bool
	ready                                  map[common.Address]bool
	calls                                  int
	factoryReads, balanceReads, readyReads int
}

func (c *chainFixture) CallContract(_ context.Context, m ethereum.CallMsg, b *big.Int) ([]byte, error) {
	c.t.Helper()
	c.calls++
	if len(c.memberFailure) > 0 && bytes.HasPrefix(m.Data, c.memberFailure) {
		return nil, context.Canceled
	}
	if b == nil || b.Int64() != 12 {
		c.t.Fatal("unpinned read")
	}
	if len(c.malformed) != 0 && bytes.HasPrefix(m.Data, c.malformed) {
		return []byte{1}, nil
	}
	if *m.To == c.factory {
		c.factoryReads++
		a := factory.NewThreeFRequestsFactory().GetABI()
		method := a.Methods["isRequest"]
		v, err := method.Inputs.Unpack(m.Data[4:])
		if err != nil {
			return nil, err
		}
		if v[0].(common.Address) == c.failedAddress {
			return nil, context.Canceled
		}
		exists := c.allExist
		for i := uint64(0); i < c.count; i++ {
			exists = exists || v[0].(common.Address) == requestAt(c.factory, i)
		}
		return method.Outputs.Pack(exists)
	}
	a := request.NewThreeFRequest().GetABI()
	method, err := a.MethodById(m.Data[:4])
	if err != nil {
		return nil, err
	}
	switch method.Name {
	case "balancesOf":
		c.balanceReads++
		v, _ := method.Inputs.Unpack(m.Data[4:])
		if v[0].(common.Address) != c.account {
			c.t.Fatal("wrong owner")
		}
		n := new(big.Int)
		if c.owned[*m.To] {
			n.SetInt64(1)
		}
		return method.Outputs.Pack(n, new(big.Int))
	case "canWithdraw":
		c.readyReads++
		if !c.owned[*m.To] {
			c.t.Fatal("read readiness for unowned request")
		}
		return method.Outputs.Pack(c.ready[*m.To])
	}
	c.t.Fatal("unexpected getter")
	return nil, nil
}
func (c *chainFixture) BatchRead(ctx context.Context, req []protocolio.ReadRequest) ([]protocolio.ReadResult, error) {
	c.groups = append(c.groups, len(req))
	out := make([]protocolio.ReadResult, len(req))
	for i, r := range req {
		if len(c.batchFailure) != 0 && bytes.HasPrefix(r.Call.Data, c.batchFailure) {
			return nil, context.DeadlineExceeded
		}
		out[i].Data, out[i].Err = c.CallContract(ctx, r.Call, r.Block)
	}
	return out, nil
}
func TestClaimsAllOwnedReadyRequestsAndSkipsPending(t *testing.T) {
	s, r, tree := fixture(t)
	cfg, _, _ := derive(s, r, tree)
	for _, count := range []uint64{0, 1, 5, 257} {
		t.Run(big.NewInt(int64(count)).String(), func(t *testing.T) {
			chain := &chainFixture{t: t, account: s.Account, factory: cfg.Factory, count: count, owned: map[common.Address]bool{}, ready: map[common.Address]bool{}}
			for i := uint64(0); i < count; i++ {
				if i%2 == 0 {
					a := requestAt(cfg.Factory, i)
					chain.owned[a] = true
					chain.ready[a] = i%4 == 0
				}
			}
			p, err := NewAutomatic(provider.Deps{Chain: chain})
			if err != nil {
				t.Fatal(err)
			}
			req, err := p.RecipeRequirements(s, r, tree)
			if err != nil || len(req.Actions) != 1 || req.Actions[0] != cfg.Key || len(req.Inputs) != 0 {
				t.Fatalf("standalone claim ownership: %+v, %v", req, err)
			}
			out, err := p.PrepareRecipe(t.Context(), s, r, tree, nil)
			if count == 0 {
				if err == nil {
					t.Fatal("empty factory runnable")
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			variants := out
			want := int((count + 3) / 4)
			if len(variants) != want {
				t.Fatalf("got %d want %d", len(variants), want)
			}
			for i, v := range variants {
				a := common.BytesToAddress(v.Actions[cfg.Key][cfg.Offset : cfg.Offset+32])
				if a != requestAt(cfg.Factory, uint64(i*4)) {
					t.Fatal("missed or repeated request")
				}
			}
			for _, size := range chain.groups {
				if size > protocolio.MaxReadBatch {
					t.Fatal("unbounded read batch")
				}
			}
		})
	}
}

func TestFactoryHintRechecksBoundaryAndAllMutableRequests(t *testing.T) {
	s, recipe, tree := fixture(t)
	cfg, _, _ := derive(s, recipe, tree)
	chain := &chainFixture{t: t, account: s.Account, factory: cfg.Factory, count: 257, owned: map[common.Address]bool{}, ready: map[common.Address]bool{}}
	first, transferred := requestAt(cfg.Factory, 0), requestAt(cfg.Factory, 1)
	chain.owned[first], chain.ready[first] = true, true
	p := &Provider{chain: chain}
	if out, err := p.PrepareRecipe(t.Context(), s, recipe, tree, nil); err != nil || len(out) != 1 {
		t.Fatal(out, err)
	}
	coldReads, balanceReads, readyReads := chain.factoryReads, chain.balanceReads, chain.readyReads
	chain.owned[transferred], chain.ready[transferred] = true, true
	chain.ready[first] = false
	out, err := p.PrepareRecipe(t.Context(), s, recipe, tree, nil)
	if err != nil || len(out) != 1 || common.BytesToAddress(out[0].Actions[cfg.Key][cfg.Offset:cfg.Offset+32]) != transferred {
		t.Fatal("transferred rights or readiness were cached", out, err)
	}
	if chain.factoryReads-coldReads != 2 || coldReads <= 2 || chain.balanceReads-balanceReads != 257 || chain.readyReads-readyReads != 2 {
		t.Fatalf("cold=%d warm=%d balances=%d readiness=%d", coldReads, chain.factoryReads-coldReads, chain.balanceReads-balanceReads, chain.readyReads-readyReads)
	}
	factoryReads := chain.factoryReads
	chain.count = 258
	newRequest := requestAt(cfg.Factory, 257)
	chain.owned[newRequest], chain.ready[newRequest] = true, true
	if out, err = p.PrepareRecipe(t.Context(), s, recipe, tree, nil); err != nil || len(out) != 2 || chain.factoryReads-factoryReads != 3 {
		t.Fatal("new request not discovered at cached boundary", out, err, chain.factoryReads-factoryReads)
	}
	chain.count = 1
	chain.ready[first] = true
	balanceReads = chain.balanceReads
	if out, err = p.PrepareRecipe(t.Context(), s, recipe, tree, nil); err != nil || len(out) != 1 || chain.balanceReads-balanceReads != 1 {
		t.Fatal("replaced factory inventory retained stale lower bound", out, err)
	}
}

func TestIncompleteDiscoveryDoesNotEmitAClaim(t *testing.T) {
	s, recipe, tree := fixture(t)
	cfg, _, err := derive(s, recipe, tree)
	if err != nil {
		t.Fatal(err)
	}
	factoryABI := factory.NewThreeFRequestsFactory().GetABI()
	requestABI := request.NewThreeFRequest().GetABI()
	for _, tc := range []struct {
		name                                   string
		malformed, batchFailure, memberFailure []byte
	}{
		{"factory membership", factoryABI.Methods["isRequest"].ID, nil, nil},
		{"balance reply", requestABI.Methods["balancesOf"].ID, nil, nil},
		{"readiness reply", requestABI.Methods["canWithdraw"].ID, nil, nil},
		{"balance transport", nil, requestABI.Methods["balancesOf"].ID, nil},
		{"readiness transport", nil, requestABI.Methods["canWithdraw"].ID, nil},
		{"balance member", nil, nil, requestABI.Methods["balancesOf"].ID},
		{"readiness member", nil, nil, requestABI.Methods["canWithdraw"].ID},
	} {
		t.Run(tc.name, func(t *testing.T) {
			address := requestAt(cfg.Factory, 0)
			backend := &chainFixture{t: t, account: s.Account, factory: cfg.Factory, count: 1,
				owned: map[common.Address]bool{address: true}, ready: map[common.Address]bool{address: true},
				malformed: tc.malformed, batchFailure: tc.batchFailure, memberFailure: tc.memberFailure}
			p, err := NewAutomatic(provider.Deps{Chain: backend})
			if err != nil {
				t.Fatal(err)
			}
			out, err := p.PrepareRecipe(t.Context(), s, recipe, tree, nil)
			if err == nil || errors.Is(err, provider.ErrNotReady) || len(out) != 0 {
				t.Fatalf("incomplete discovery yielded %v (%v)", out, err)
			}
			if len(tc.memberFailure) != 0 && !errors.Is(err, context.Canceled) {
				t.Fatalf("lost canceled member: %v", err)
			}
			backend.malformed, backend.batchFailure, backend.memberFailure = nil, nil, nil
			out, err = p.PrepareRecipe(t.Context(), s, recipe, tree, nil)
			if err != nil || len(out) != 1 || common.BytesToAddress(out[0].Actions[cfg.Key][cfg.Offset:cfg.Offset+32]) != address {
				t.Fatalf("retry failed to recover owned request: %+v (%v)", out, err)
			}
		})
	}
}

func TestInterruptedFactorySearchPreservesLastVerifiedCount(t *testing.T) {
	s, r, tree := fixture(t)
	cfg, _, _ := derive(s, r, tree)
	for _, tc := range []struct {
		name        string
		hint, index uint64
	}{
		{"first membership", 0, 0},
		{"exponential bound", 0, 4},
		{"binary search", 0, 6},
		{"cached last", 3, 2},
		{"cached next", 3, 3},
	} {
		t.Run(tc.name, func(t *testing.T) {
			chain := &chainFixture{t: t, factory: cfg.Factory, account: s.Account, count: 7, failedAddress: requestAt(cfg.Factory, tc.index)}
			hint := factoryHint{chainID: s.ChainID.String(), factory: cfg.Factory, count: tc.hint}
			p := &Provider{chain: chain, hint: hint}
			if n, err := p.count(t.Context(), chain, s, cfg.Factory); !errors.Is(err, context.Canceled) || n != 0 || p.hint != hint {
				t.Fatalf("interrupted count=%d, hint=%+v, err=%v", n, p.hint, err)
			}
			chain.failedAddress = common.Address{}
			if n, err := p.count(t.Context(), chain, s, cfg.Factory); err != nil || n != 7 || p.hint.count != 7 {
				t.Fatalf("rediscovery count=%d err=%v", n, err)
			}
		})
	}
}

func TestFactoryMembershipSearchStopsAtNonceBound(t *testing.T) {
	s, r, tree := fixture(t)
	cfg, _, _ := derive(s, r, tree)
	chain := &chainFixture{t: t, factory: cfg.Factory, account: s.Account, allExist: true}
	p := &Provider{chain: chain}
	// Every request consumes three consecutive factory nonces from nonce seven.
	const lastCount = (math.MaxUint64-9)/3 + 1
	for scan := 0; scan < 2; scan++ {
		before := chain.factoryReads
		n, err := p.count(t.Context(), chain, s, cfg.Factory)
		if err != nil || n != lastCount || (scan == 1 && chain.factoryReads-before != 1) {
			t.Fatalf("count=%d, reads=%d err=%v", n, chain.factoryReads-before, err)
		}
	}
}

func TestClaimRequiresExactAuthorizedFactoryLayout(t *testing.T) {
	s, r, tree := fixture(t)
	actions, err := recipes.ManagedActions(r, tree)
	if err != nil {
		t.Fatal(err)
	}
	binding := account.NewRecipeCapability()
	for _, name := range []string{"wrong owner", "broken capability", "missing query", "invalid query", "zero factory", "trailing calldata"} {
		t.Run(name, func(t *testing.T) {
			action := actions[0]
			switch name {
			case "wrong owner":
				action.Leaf.Target = common.Address{1}
			case "broken capability":
				action.Leaf.Data = action.Leaf.Data[:100]
			case "missing query":
				action.Leaf.Data = binding.PackExecute(nil, nil, nil)
			case "invalid query":
				action.Leaf.Data = binding.PackExecute([][]byte{{1, 2, 3}}, nil, nil)
			case "zero factory":
				action.Leaf.Data, _ = claimTemplate(s.Account, common.Address{})
			case "trailing calldata":
				action.Leaf.Data = append(bytes.Clone(action.Leaf.Data), 0)
			}
			if _, _, ok := claimLayout(action, s.Account); ok {
				t.Fatal("recognized an unauthorized capability")
			}
		})
	}
}

func TestProviderRecognizesOnlyStandaloneClaims(t *testing.T) {
	if _, err := NewAutomatic(provider.Deps{}); err == nil {
		t.Fatal("missing chain accepted")
	}
	for _, tc := range []struct {
		name    string
		invalid bool
	}{
		{"conditional", false},
		{"extra step", false},
		{"missing tree", true},
		{"unpinned", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, r, tree := fixture(t)
			switch tc.name {
			case "conditional":
				r.Steps[0][32] = 0
			case "extra step":
				r.Steps = append(r.Steps, r.Steps[0])
			case "missing tree":
				tree = nil
			case "unpinned":
				s.BlockNumber = nil
			}
			chain := &chainFixture{t: t, account: s.Account}
			p, err := NewAutomatic(provider.Deps{Chain: chain})
			if err != nil {
				t.Fatal(err)
			}
			req, err := p.RecipeRequirements(s, r, tree)
			if tc.name != "unpinned" && (len(req.Actions) != 0 || (err != nil) != tc.invalid) {
				t.Fatalf("requirements %+v %v", req, err)
			}
			out, err := p.PrepareRecipe(t.Context(), s, r, tree, nil)
			if chain.calls != 0 {
				t.Fatalf("unused claims reader received %d calls", chain.calls)
			}
			if tc.invalid {
				if err == nil || len(out) != 0 {
					t.Fatalf("invalid recipe produced %+v, err=%v", out, err)
				}
				return
			}
			if err != nil || len(out) != 1 || len(out[0].Actions) != 0 {
				t.Fatalf("emitted %+v, err=%v", out, err)
			}
		})
	}
}
