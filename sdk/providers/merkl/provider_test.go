package merkl

import (
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/go-errors/errors"
	binding "github.com/symbioticfi/merkle-executor/sdk/bindings/merkldistributor"
	multicall "github.com/symbioticfi/merkle-executor/sdk/bindings/multicall3"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	wire "github.com/symbioticfi/merkle-executor/sdk/protocoltypes"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

type reader func(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error)

func (f reader) CallContract(c context.Context, m ethereum.CallMsg, b *big.Int) ([]byte, error) {
	return f(c, m, b)
}
func addr(n int64) common.Address { return common.BigToAddress(big.NewInt(n)) }
func TestMerklProofViemGolden(t *testing.T) {
	sibling := common.HexToHash("0x" + strings.Repeat("11", 32))
	root := common.HexToHash("0xd98400418a73f31e4b681498ddc089b9c9b92f409942f76789590c1cae24f0ab")
	if !VerifyProof(addr(3), addr(1), big.NewInt(100), [][32]byte{sibling}, root) {
		t.Fatal("independent viem proof vector rejected")
	}
	if VerifyProof(addr(3), addr(1), big.NewInt(99), [][32]byte{sibling}, root) {
		t.Fatal("incorrect cumulative amount accepted")
	}
}
func TestPrepareCumulativeSelfClaim(t *testing.T) {
	for _, test := range []string{"valid", "wrong-root", "redirected", "duplicate-token", "proof-layout", "already-claimed"} {
		t.Run(test, func(t *testing.T) {
			sibling := common.HexToHash("0x" + strings.Repeat("11", 32))
			root := common.HexToHash("0xd98400418a73f31e4b681498ddc089b9c9b92f409942f76789590c1cae24f0ab")
			reward := wire.MerklReward{Token: wire.MerklToken{Address: addr(1).Hex(), Decimals: 6}, Amount: "100", Claimed: "70", Pending: "500", Proofs: []string{sibling.Hex()}}
			rows := []wire.MerklReward{reward}
			if test == "duplicate-token" {
				rows = append(rows, reward)
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/v4/users/"+strings.ToLower(addr(3).Hex())+"/rewards" || r.URL.Query().Get("chainId") != "1" {
					t.Error("wrong rewards path")
				}
				_ = json.NewEncoder(w).Encode([]wire.MerklEntry{{Chain: wire.MerklChain{ID: 1}, Rewards: rows}})
			}))
			defer srv.Close()
			a := binding.NewMerklDistributor()
			abi := a.GetABI()
			chain := reader(func(_ context.Context, m ethereum.CallMsg, b *big.Int) ([]byte, error) {
				if b.Cmp(big.NewInt(12)) != 0 || *m.To != addr(4) {
					t.Error("unbound read")
				}
				method, e := abi.MethodById(m.Data[:4])
				if e != nil {
					return nil, e
				}
				switch method.Name {
				case "getMerkleRoot":
					if test == "wrong-root" {
						return method.Outputs.Pack([32]byte{})
					}
					return method.Outputs.Pack(root)
				case "claimed":
					n := int64(80)
					if test == "already-claimed" {
						n = 100
					}
					return method.Outputs.Pack(big.NewInt(n), big.NewInt(500), root)
				case "claimRecipient":
					if test == "redirected" || test == "recipient override" {
						return method.Outputs.Pack(addr(9))
					}
					return method.Outputs.Pack(common.Address{})
				default:
					t.Fatalf("unexpected %s", method.Name)
				}
				return nil, nil
			})
			payload, e := a.TryPackClaim([]common.Address{addr(3)}, []common.Address{addr(1)}, []*big.Int{big.NewInt(100)}, [][][32]byte{{sibling}})
			if e != nil {
				t.Fatal(e)
			}
			if len(payload) != 452 {
				t.Fatalf("claim ABI layout changed: %d", len(payload))
			}
			cfg := Config{HTTP: protocolio.HTTPConfig{URL: srv.URL}, Distributor: addr(4).Hex(), Multicall3: addr(5).Hex(), Tokens: []string{addr(1).Hex()}, ProofCapacities: []int{1}, Action: "0:0", CalldataBytes: len(payload), ClaimableInputs: []uint{1}}
			if test == "proof-layout" {
				cfg.ProofCapacities[0] = 2
			}
			p, e := New(cfg, provider.Deps{Chain: multicallReader(t, []common.Address{addr(1)}, chain), HTTP: srv.Client()})
			if e != nil {
				t.Fatal(e)
			}
			out, e := p.Prepare(context.Background(), provider.Snapshot{ChainID: big.NewInt(1), BlockNumber: big.NewInt(12), Account: addr(3), Timestamp: 1000})
			if test != "valid" {
				if e == nil {
					t.Fatalf("invalid %s accepted", test)
				}
				return
			}
			if e != nil {
				t.Fatal(e)
			}
			if out.Inputs[1] != "20" || hexutil.Encode(out.Actions["0:0"]) != hexutil.Encode(payload) {
				t.Fatal("claim did not use cumulative amount/current claimed balance")
			}
		})
	}
}

func TestPrepareIdlesOnlyAfterValidEmptyWork(t *testing.T) {
	for _, test := range []string{"no-chain", "no-token", "pending-only", "invalid-pending", "fully-claimed", "bad-proof", "redirected", "rpc-error", "malformed-response"} {
		t.Run(test, func(t *testing.T) {
			sibling := common.HexToHash("0x" + strings.Repeat("11", 32))
			root := common.HexToHash("0xd98400418a73f31e4b681498ddc089b9c9b92f409942f76789590c1cae24f0ab")
			reward := wire.MerklReward{Token: wire.MerklToken{Address: addr(1).Hex(), Decimals: 6}, Amount: "100", Claimed: "80", Pending: "0", Proofs: []string{sibling.Hex()}}
			entries := []wire.MerklEntry{{Chain: wire.MerklChain{ID: 1}, Rewards: []wire.MerklReward{reward}}}
			switch test {
			case "no-chain":
				entries = []wire.MerklEntry{}
			case "no-token":
				entries[0].Rewards = []wire.MerklReward{}
			case "pending-only", "invalid-pending":
				reward.Amount, reward.Claimed, reward.Pending = "0", "0", "3"
				reward.Proofs = []string{}
				if test == "invalid-pending" {
					reward.Pending = ""
				}
				entries[0].Rewards[0] = reward
			case "malformed-response":
				entries[0].Rewards = nil
			}
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _ = json.NewEncoder(w).Encode(entries) }))
			defer srv.Close()
			rpcCalls := 0
			abi := binding.NewMerklDistributor().GetABI()
			chain := reader(func(_ context.Context, m ethereum.CallMsg, b *big.Int) ([]byte, error) {
				rpcCalls++
				if test == "rpc-error" {
					return nil, errors.New("local RPC unavailable")
				}
				if b.Int64() != 12 || *m.To != addr(4) {
					t.Error("claim read not pinned")
				}
				method, e := abi.MethodById(m.Data[:4])
				if e != nil {
					return nil, e
				}
				switch method.Name {
				case "getMerkleRoot":
					if test == "bad-proof" {
						return method.Outputs.Pack(common.HexToHash("0x1234"))
					}
					return method.Outputs.Pack(root)
				case "claimed":
					claimed := int64(95)
					if test == "fully-claimed" {
						claimed = 100
					}
					return method.Outputs.Pack(big.NewInt(claimed), big.NewInt(900), root)
				case "claimRecipient":
					if test == "redirected" {
						return method.Outputs.Pack(addr(9))
					}
					return method.Outputs.Pack(common.Address{})
				}
				t.Fatalf("unexpected method %s", method.Name)
				return nil, nil
			})
			cfg := Config{HTTP: protocolio.HTTPConfig{URL: srv.URL}, Distributor: addr(4).Hex(), Multicall3: addr(5).Hex(), Tokens: []string{addr(1).Hex()}, ProofCapacities: []int{1}, Action: "7:0", CalldataBytes: 452, ClaimableInputs: []uint{4}}
			p, e := New(cfg, provider.Deps{Chain: multicallReader(t, []common.Address{addr(1)}, chain), HTTP: srv.Client()})
			if e != nil {
				t.Fatal(e)
			}
			out, e := p.Prepare(context.Background(), provider.Snapshot{ChainID: big.NewInt(1), BlockNumber: big.NewInt(12), Account: addr(3), Timestamp: 1000})
			switch test {
			case "invalid-pending", "bad-proof", "redirected", "rpc-error", "malformed-response":
				if e == nil || errors.Is(e, provider.ErrNotReady) {
					t.Fatalf("invalid response became idle: %+v %v", out, e)
				}
				return
			}
			if !errors.Is(e, provider.ErrNotReady) || len(out.Actions) != 0 {
				t.Fatalf("valid empty work was not idle: %+v %v", out, e)
			}
			if (test == "no-chain" || test == "no-token" || test == "pending-only") && rpcCalls != 0 {
				t.Fatal("empty rewards performed unnecessary claim reads")
			}
		})
	}
}

func TestDirectClaimConfigurationBounds(t *testing.T) {
	chain := reader(func(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
		t.Fatal("unexpected chain access")
		return nil, nil
	})
	base := func() Config {
		return Config{HTTP: protocolio.HTTPConfig{URL: "https://merkl.invalid"}, Multicall3: addr(2).Hex(), Distributor: addr(3).Hex(), Tokens: []string{addr(4).Hex(), addr(5).Hex()}, ProofCapacities: []int{1, 1}, ClaimableInputs: []uint{0, 1}, CalldataBytes: 452, Action: "2:0"}
	}
	for _, tc := range []struct {
		name   string
		change func(*Config)
	}{
		{"action", func(c *Config) { c.Action = "x" }},
		{"capacity count", func(c *Config) { c.ProofCapacities = nil }},
		{"payload", func(c *Config) { c.CalldataBytes = 131073 }},
		{"input count", func(c *Config) { c.ClaimableInputs = []uint{0} }},
		{"large input", func(c *Config) { c.ClaimableInputs[0] = 4096 }},
		{"duplicate input", func(c *Config) { c.ClaimableInputs[0] = 1 }},
		{"distributor", func(c *Config) { c.Distributor = "" }},
		{"token address", func(c *Config) { c.Tokens[1] = "0x2" }},
		{"duplicate token", func(c *Config) { c.Tokens[1] = c.Tokens[0] }},
		{"proof length", func(c *Config) { c.ProofCapacities[0] = 65 }},
		{"HTTP endpoint", func(c *Config) { c.HTTP.URL = "file:///bad" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := base()
			tc.change(&c)
			if _, err := New(c, provider.Deps{Chain: chain}); err == nil {
				t.Fatal("invalid provider configured")
			}
		})
	}
	if _, err := New(base(), provider.Deps{}); err == nil {
		t.Fatal("accepted missing chain")
	}
	if _, err := NewAutomatic(provider.Deps{}); err == nil {
		t.Fatal("accepted missing automatic chain")
	}
	p, err := New(base(), provider.Deps{Chain: chain})
	if err != nil {
		t.Fatal(err)
	}
	for _, s := range []provider.Snapshot{{}, {ChainID: new(big.Int).Lsh(big.NewInt(1), 65), BlockNumber: big.NewInt(1), Account: addr(1)}} {
		if _, err := p.Prepare(t.Context(), s); err == nil {
			t.Fatal("accepted invalid snapshot")
		}
	}
}

func TestRewardIndexRejectsAmbiguousOrMalformedRows(t *testing.T) {
	valid := wire.MerklEntry{Chain: wire.MerklChain{ID: 1}, Rewards: []wire.MerklReward{}}
	other := valid
	other.Chain.ID = 2
	if set, err := indexRewards([]wire.MerklEntry{other, valid}, 1); err != nil || len(set.rows) != 0 {
		t.Fatal(set, err)
	}
	if _, err := indexRewards([]wire.MerklEntry{valid, other, valid}, 1); err == nil {
		t.Fatal("accepted ambiguous chain entries")
	}
	valid.Rewards = []wire.MerklReward{{Token: wire.MerklToken{Address: "0x1"}}}
	if _, err := indexRewards([]wire.MerklEntry{valid}, 1); err == nil {
		t.Fatal("accepted malformed token address")
	}
}

func TestClaimRejectsInvalidCumulativeState(t *testing.T) {
	token, user := addr(1), addr(2)
	p := Provider{tokens: []common.Address{token}, cfg: Config{ProofCapacities: []int{0}, Action: "1:0", CalldataBytes: 420}}
	root := crypto.Keccak256Hash(protocolio.AddressWord(user), protocolio.AddressWord(token), protocolio.Word(big.NewInt(20)))
	replies := func() []multicall.Multicall3Result {
		return []multicall.Multicall3Result{
			{Success: true, ReturnData: root.Bytes()}, {Success: true, ReturnData: make([]byte, 32)},
			{Success: true, ReturnData: make([]byte, 96)}, {Success: true, ReturnData: make([]byte, 32)},
		}
	}
	for _, tc := range []struct {
		name   string
		change func(*wire.MerklReward, *[]multicall.Multicall3Result)
	}{
		{"truncated replies", func(_ *wire.MerklReward, r *[]multicall.Multicall3Result) { *r = (*r)[:3] }},
		{"uint208 overflow", func(r *wire.MerklReward, _ *[]multicall.Multicall3Result) {
			r.Amount = new(big.Int).Lsh(big.NewInt(1), 208).String()
		}},
		{"excess API claim", func(r *wire.MerklReward, _ *[]multicall.Multicall3Result) { r.Claimed = "21" }},
		{"invalid decimals", func(r *wire.MerklReward, _ *[]multicall.Multicall3Result) { r.Token.Decimals = 256 }},
		{"overlong proof", func(r *wire.MerklReward, _ *[]multicall.Multicall3Result) { r.Proofs = []string{root.Hex()} }},
		{"stale API amount", func(_ *wire.MerklReward, r *[]multicall.Multicall3Result) { (*r)[2].ReturnData[31] = 21 }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reward := wire.MerklReward{Amount: "20", Claimed: "0", Pending: "0", Token: wire.MerklToken{Address: token.Hex()}}
			values := replies()
			tc.change(&reward, &values)
			out, _, err := p.prepareRewards(provider.Snapshot{Account: user}, rewardSet{rows: map[common.Address]*wire.MerklReward{token: &reward}}, func() ([]multicall.Multicall3Result, error) { return values, nil })
			if err == nil || errors.Is(err, provider.ErrNotReady) || len(out.Actions) != 0 {
				t.Fatal(out, err)
			}
		})
	}
}

func TestAutomaticPreflightAndSnapshotErrors(t *testing.T) {
	s, r, tree := frontendClaims(t)
	p, err := NewAutomatic(provider.Deps{Chain: reader(nil)})
	if err != nil {
		t.Fatal(err)
	}
	if o, err := p.PrepareRecipe(t.Context(), s, recipes.Recipe{}, tree, nil); err != nil || len(o) != 1 || len(o[0].Actions) != 0 {
		t.Fatal(o, err)
	}
	bad := recipes.Recipe{Steps: [][]byte{{255}}}
	if _, err := p.RecipeRequirements(s, bad, tree); err == nil {
		t.Fatal("accepted invalid requirements")
	}
	if _, err := p.PrepareRecipe(t.Context(), s, bad, tree, nil); err == nil {
		t.Fatal("prepared invalid recipe")
	}
	for _, id := range []*big.Int{nil, new(big.Int).Lsh(big.NewInt(1), 65)} {
		s.ChainID = id
		if _, err := p.PrepareRecipe(t.Context(), s, r, tree, nil); err == nil {
			t.Fatal("accepted invalid chain")
		}
	}
}

func TestUnavailableRewardAndOptionalGate(t *testing.T) {
	p := &Automatic{}
	s := provider.Snapshot{Account: addr(1), ChainID: big.NewInt(1), BlockNumber: big.NewInt(1)}
	for _, tc := range []struct {
		name   string
		tokens []string
		absent bool
	}{
		{"absent runtime reward", []string{common.Address{}.Hex()}, true},
		{"ambiguous runtime reward", []string{common.Address{}.Hex(), addr(3).Hex()}, false},
		{"invalid fixed carrier", []string{addr(3).Hex()}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			_, out, _, err := p.prepareClaim(s, Config{Tokens: tc.tokens}, rewardSet{}, nil, nil)
			if err == nil || errors.Is(err, errAbsentReward) != tc.absent || len(out.Actions) != 0 {
				t.Fatal(out, err)
			}
		})
	}
	gate := recipeClaim{action: recipes.ManagedAction{Step: 0}, cfg: Config{ClaimableInputs: []uint{0}}}
	ref := new(big.Int).Lsh(big.NewInt(1), 216)
	call, err := nestedCallArgs.Pack(addr(3), []byte{1, 2, 3, 4}, []*big.Int{ref})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		step    []byte
		wantErr bool
	}{
		{append([]byte{recipes.Call}, call...), false}, {[]byte{255}, true},
	} {

		ok, err := canIdleAbsentClaim(recipes.Recipe{Steps: [][]byte{{recipes.Min}, tc.step}}, gate)
		if ok || (err != nil) != tc.wantErr {
			t.Fatal(ok, err)
		}
	}
}

func TestRewardFetchErrors(t *testing.T) {
	for _, body := range []string{"[", "null"} {
		t.Run(body, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write([]byte(body)) }))
			defer srv.Close()
			client, err := protocolio.NewHTTP(protocolio.HTTPConfig{URL: srv.URL}, srv.Client())
			if err != nil {
				t.Fatal(err)
			}
			if _, err := rewards(t.Context(), client, addr(1), big.NewInt(1)); err == nil || errors.Is(err, provider.ErrNotReady) {
				t.Fatal("invalid reward API body classified as usable", err)
			}
		})
	}
}

func TestStandaloneClaimHonorsPinnedToken(t *testing.T) {
	s := provider.Snapshot{Account: addr(1)}
	wanted, other := addr(2), addr(3)
	claim := recipeClaim{cfg: Config{Tokens: []string{wanted.Hex()}}, layout: &claimLayout{tokens: []common.Address{wanted}}}
	p := &Automatic{}
	// A ready reward for another asset is insufficient. The provider must
	// return idle without trying a getter or substituting that token.
	if outputs, err := p.prepareAll(t.Context(), s, claim, rewardSet{rows: map[common.Address]*wire.MerklReward{other: {}}}); len(outputs) != 0 || !errors.Is(err, provider.ErrNotReady) {
		t.Fatal(outputs, err)
	}
	// A matching token reaches carrier validation. Errors must surface without
	// creating an execution or becoming an idle outcome.
	if outputs, err := p.prepareAll(t.Context(), s, claim, rewardSet{rows: map[common.Address]*wire.MerklReward{wanted: {}}}); len(outputs) != 0 || err == nil || errors.Is(err, provider.ErrNotReady) {
		t.Fatal(outputs, err)
	}
}
