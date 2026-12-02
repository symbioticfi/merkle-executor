package threef

import (
	"bytes"
	"context"
	"math/big"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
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
	if *msg.To == c.account && bytes.Equal(msg.Data, ethereumAccountSelector) {
		return common.LeftPadBytes(c.ethereumAccount.Bytes(), 32), nil
	}
	if bytes.Equal(msg.Data, assetSelector) {
		return common.LeftPadBytes(c.assets[*msg.To].Bytes(), 32), nil
	}
	return c.chainFixture.CallContract(ctx, msg, block)
}

func TestBaseClaimsUseTheCompiledRecipeAndOnlyReadyUSDCRequests(t *testing.T) {
	s, recipe, tree := readFixture(t, "testdata/frontend-base-claim.json")
	cfg, ok, err := derive(s, recipe, tree)
	if err != nil || !ok || cfg.BaseManager == (common.Address{}) {
		t.Fatalf("Curator Base claim not recognized: %v", err)
	}
	first, other, pending := requestAt(baseFactory, 0), requestAt(baseFactory, 1), requestAt(baseFactory, 2)
	base := &baseChainFixture{
		chainFixture: &chainFixture{
			t: t, account: cfg.BaseManager, factory: baseFactory, count: 3,
			owned: map[common.Address]bool{first: true, other: true, pending: true},
			ready: map[common.Address]bool{first: true, other: true},
		},
		ethereumAccount: s.Account,
		assets:          map[common.Address]common.Address{first: baseUSDC, other: common.HexToAddress("0x1234")},
	}
	p := &Provider{base: base}
	requirements, err := p.RecipeRequirements(s, recipe, tree)
	if err != nil || len(requirements.Actions) != 1 || requirements.Actions[0] != cfg.Key {
		t.Fatalf("Base claim requirements %+v: %v", requirements, err)
	}
	out, err := p.PrepareRecipe(t.Context(), s, recipe, tree, nil)
	if err != nil || len(out) != 1 {
		t.Fatalf("got %d eligible Base claim(s): %v", len(out), err)
	}
	if got := common.BytesToAddress(out[0].Actions[cfg.Key][cfg.Offset : cfg.Offset+32]); got != first {
		t.Fatalf("claimed %s, want %s", got, first)
	}
	if _, _, err := recipes.Assemble(recipe, tree, nil, out[0].Actions, nil); err != nil {
		t.Fatalf("provider output does not satisfy actual Curator permissions: %v", err)
	}
	base.ethereumAccount = common.HexToAddress("0x1234")
	if _, err := p.PrepareRecipe(t.Context(), s, recipe, tree, nil); err == nil {
		t.Fatal("accepted a manager bound to another Ethereum strategy account")
	}
}

func TestBaseClaimRejectsChangesToTheFixedPortalPayload(t *testing.T) {
	_, recipe, tree := readFixture(t, "testdata/frontend-base-claim.json")
	actions, err := recipes.ManagedActions(recipe, tree)
	if err != nil {
		t.Fatal(err)
	}
	for i, mask := range actions[0].Leaf.DataMask {
		if mask != 0 {
			continue
		}
		changed := actions[0]
		changed.Leaf.Data = bytes.Clone(changed.Leaf.Data)
		changed.Leaf.Data[i] ^= 1
		// The fixed nonzero manager is derived, then independently checked on Base.
		if i >= 16 && i < 36 {
			continue
		}
		if _, ok := baseClaimLayout(changed); ok {
			t.Fatalf("accepted modified fixed portal calldata byte %d", i)
		}
	}
}
