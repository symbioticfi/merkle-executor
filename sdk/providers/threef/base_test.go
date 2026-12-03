package threef

import (
	"bytes"
	"context"
	"math/big"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	request "github.com/symbioticfi/merkle-executor/sdk/bindings/threefrequest"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

type baseChainFixture struct {
	*chainFixture
	ethereumAccount common.Address
	assets          map[common.Address]common.Address
}

func (c *baseChainFixture) HeaderByNumber(context.Context, *big.Int) (*types.Header, error) {
	return &types.Header{Number: big.NewInt(12)}, nil
}

func (c *baseChainFixture) CallContract(ctx context.Context, msg ethereum.CallMsg, block *big.Int) ([]byte, error) {
	c.t.Helper()
	if block == nil || block.Int64() != 12 {
		c.t.Fatal("unpinned Base read")
	}
	if *msg.To == c.account && bytes.HasPrefix(msg.Data, roleSelector) {
		want := common.BigToAddress(new(big.Int).Add(c.ethereumAccount.Big(), baseAliasOffset))
		return packed(roleResult, common.BytesToAddress(msg.Data[36:68]) == want, uint32(0)), nil
	}
	if bytes.Equal(msg.Data, assetSelector) {
		return common.LeftPadBytes(c.assets[*msg.To].Bytes(), 32), nil
	}
	if bytes.Equal(msg.Data, request.NewThreeFRequest().PackBurnAll(c.account, c.account)) {
		if msg.From != c.account {
			c.t.Fatal("redemption was not simulated from the maker")
		}
		return packed(request.NewThreeFRequest().GetABI().Methods["burnAll"].Outputs, big.NewInt(200), big.NewInt(5), big.NewInt(100), big.NewInt(3)), nil
	}
	return c.chainFixture.CallContract(ctx, msg, block)
}

func TestBaseClaimsUseTheCompiledRecipeAndOnlyReadyUSDCRequests(t *testing.T) {
	for _, tc := range []struct {
		name        string
		baseChainID uint64
	}{
		{"frontend-base-claim", 8453},
		{"frontend-base-sepolia-claim", 84532},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkBaseClaim(t, "testdata/"+tc.name+".json", tc.baseChainID)
		})
	}
}

func checkBaseClaim(t *testing.T, fixture string, baseChainID uint64) {
	t.Helper()
	s, recipe, tree := readFixture(t, fixture)
	cfg, ok, err := derive(s, recipe, tree)
	if err != nil || !ok || cfg.BaseManager == (common.Address{}) || cfg.BaseChainID != baseChainID {
		t.Fatalf("Curator Base claim not recognized: %v", err)
	}
	route := baseClaimRoutes[cfg.BaseChainID]
	first, other, pending := requestAt(route.factory, 0), requestAt(route.factory, 1), requestAt(route.factory, 2)
	base := &baseChainFixture{
		chainFixture: &chainFixture{
			t: t, account: cfg.BaseManager, factory: route.factory, count: 3,
			owned: map[common.Address]bool{first: true, other: true, pending: true},
			ready: map[common.Address]bool{first: true, other: true},
		},
		ethereumAccount: s.Account,
		assets:          map[common.Address]common.Address{first: route.asset, other: common.HexToAddress("0x1234")},
	}
	p := &Provider{base: base}
	requirements, err := p.RecipeRequirements(s, recipe, tree)
	if err != nil || len(requirements.Inputs) != 2 || requirements.Inputs[0] != 0 || requirements.Inputs[1] != 1 || len(requirements.Actions) != 0 {
		t.Fatalf("Base claim requirements %+v: %v", requirements, err)
	}
	out, err := p.PrepareRecipe(t.Context(), s, recipe, tree, nil)
	if err != nil || len(out) != 1 {
		t.Fatalf("got %d eligible Base claim(s): %v", len(out), err)
	}
	if got := out[0].Inputs[0]; got != first.Big().String() {
		t.Fatalf("claimed %s, want %s", got, first)
	}
	if got := out[0].Inputs[1]; got != "103" {
		t.Fatalf("bridge amount %s, want the sum of simulated principal and yield", got)
	}
	if _, _, err := recipes.Assemble(recipe, tree, out[0].Inputs, nil, nil); err != nil {
		t.Fatalf("provider output does not satisfy actual Curator permissions: %v", err)
	}
	otherNetwork := s
	otherNetwork.ChainID = big.NewInt(1)
	if s.ChainID.Int64() == 1 {
		otherNetwork.ChainID = big.NewInt(11155111)
	}
	if _, supported, err := derive(otherNetwork, recipe, tree); err != nil || supported {
		t.Fatalf("accepted a claim committed to the other network: %v", err)
	}
	base.ethereumAccount = common.HexToAddress("0x1234")
	if _, err := p.PrepareRecipe(t.Context(), s, recipe, tree, nil); err == nil {
		t.Fatal("accepted a manager bound to another Ethereum strategy account")
	}
}

func TestBaseClaimRejectsChangesToTheFixedPortalPayload(t *testing.T) {
	snapshot, recipe, tree := readFixture(t, "testdata/frontend-base-claim.json")
	actions, err := recipes.ManagedActions(recipe, tree)
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct{ action, offset int }{
		{0, 0},                              // Portal selector
		{0, 35},                             // Manager
		{0, executePayload + 35},            // Burn source
		{1, executePayload + 35},            // Approval spender
		{2, executePayload + 4 + 2*32 + 31}, // Recipient
		{2, executePayload + 4 + 5*32 + 31}, // Bridge fee
		{3, 99},                             // Clear dispatch gas
	} {
		changed := append([]recipes.ManagedAction(nil), actions...)
		changed[tc.action].Leaf.Data = bytes.Clone(actions[tc.action].Leaf.Data)
		changed[tc.action].Leaf.Data[tc.offset] ^= 1
		if _, ok := baseClaimRoutes[8453].baseClaimLayout(changed, snapshot.Account); ok {
			t.Fatalf("accepted modified fixed calldata for action %d at byte %d", tc.action, tc.offset)
		}
	}
}
