package iris

import (
	"bytes"
	"context"
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

func manageStep(hash common.Hash, gate int64, bindings ...*big.Int) []byte {
	return append([]byte{recipes.Manage}, pack(manageArgs, big.NewInt(gate), [][32]byte{hash}, [][]*big.Int{bindings})...)
}

func proceedsFixture(t *testing.T, pinAmount bool) (provider.Snapshot, recipes.Recipe, *recipes.Tree) {
	t.Helper()
	s := provider.Snapshot{ChainID: big.NewInt(1), BlockNumber: big.NewInt(42), Account: common.Address{19: 0xa1}}
	data := coreABI.PackClaim(common.Address{}, new(big.Int), s.Account, s.Account)
	mask := make([]byte, len(data))
	for i := 4; i < 68; i++ {
		mask[i] = 0xff
	}
	if pinAmount {
		mask[67] = 0xfe
	}
	leaf := recipes.Leaf{Target: mainnetCore, Value: new(big.Int), Data: data, DataMask: mask}
	var err error
	leaf.Hash, err = recipes.HashLeaf(leaf)
	if err != nil {
		t.Fatal(err)
	}
	r := recipes.Recipe{Steps: [][]byte{manageStep(leaf.Hash, 1)}}
	return s, r, &recipes.Tree{Root: leaf.Hash, Leaves: []recipes.Leaf{leaf}}
}

func TestMatchesIrisProceeds(t *testing.T) {
	for _, tc := range []struct {
		name string
		edit func(*provider.Snapshot, *recipes.Recipe, *recipes.Leaf)
	}{
		{"exact recipe", nil},
		{"wrong core", func(_ *provider.Snapshot, _ *recipes.Recipe, l *recipes.Leaf) { l.Target[0] ^= 1 }},
		{"unpinned receiver", func(_ *provider.Snapshot, _ *recipes.Recipe, l *recipes.Leaf) { l.DataMask[131] = 1 }},
		{"different receiver", func(_ *provider.Snapshot, _ *recipes.Recipe, l *recipes.Leaf) { l.Data[131] ^= 1 }},
		{"unpinned onBehalf", func(_ *provider.Snapshot, _ *recipes.Recipe, l *recipes.Leaf) { l.DataMask[99] = 1 }},
		{"different onBehalf", func(_ *provider.Snapshot, _ *recipes.Recipe, l *recipes.Leaf) { l.Data[99] ^= 1 }},
		{"unpinned selector", func(_ *provider.Snapshot, _ *recipes.Recipe, l *recipes.Leaf) { l.DataMask[0] = 1 }},
		{"different selector", func(_ *provider.Snapshot, _ *recipes.Recipe, l *recipes.Leaf) { l.Data[0] ^= 1 }},
		{"wrong chain", func(s *provider.Snapshot, _ *recipes.Recipe, _ *recipes.Leaf) { s.ChainID = big.NewInt(8453) }},
		{"has queries", func(_ *provider.Snapshot, r *recipes.Recipe, _ *recipes.Leaf) { r.Queries = [][]byte{{}} }},
		{"extra step", func(_ *provider.Snapshot, r *recipes.Recipe, _ *recipes.Leaf) { r.Steps = append(r.Steps, r.Steps[0]) }},
		{"nonzero value", func(_ *provider.Snapshot, _ *recipes.Recipe, l *recipes.Leaf) { l.Value = big.NewInt(1) }},
		{"closed gate", func(_ *provider.Snapshot, r *recipes.Recipe, l *recipes.Leaf) { r.Steps[0] = manageStep(l.Hash, 0) }},
		{"has binding", func(_ *provider.Snapshot, r *recipes.Recipe, l *recipes.Leaf) {
			r.Steps[0] = manageStep(l.Hash, 1, new(big.Int).Lsh(big.NewInt(0x401), 216))
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, r, tree := proceedsFixture(t, false)
			if !bytes.Equal(tree.Leaves[0].Data[:4], common.FromHex("0xc83958d1")) {
				t.Fatal("unexpected Iris claim selector")
			}
			if tc.edit != nil {
				leaf := &tree.Leaves[0]
				tc.edit(&s, &r, leaf)
				hash, err := recipes.HashLeaf(*leaf)
				if err != nil {
					t.Fatal(err)
				}
				for i, step := range r.Steps {
					r.Steps[i] = bytes.ReplaceAll(step, leaf.Hash[:], hash[:])
				}
				leaf.Hash, tree.Root = hash, hash
			}
			req, err := (&Provider{}).RecipeRequirements(s, r, tree)
			var want []string
			if tc.edit == nil {
				want = []string{"0:0"}
			}
			// Permission lookup rejects payable leaves before protocol matching.
			wantErr := tc.name == "nonzero value"
			if (err != nil) != wantErr || !slices.Equal(req.Actions, want) || len(req.Inputs) != 0 {
				t.Fatalf("proceeds requirement = %v, %v; want actions %v and error %t", req, err, want, wantErr)
			}
		})
	}
}

type proceedsChain struct {
	chainFixture
	balances [2]int64
	batches  []int
}

func (c *proceedsChain) BatchRead(ctx context.Context, requests []protocolio.ReadRequest) ([]protocolio.ReadResult, error) {
	c.batches = append(c.batches, len(requests))
	results := make([]protocolio.ReadResult, len(requests))
	for i, req := range requests {
		if req.Kind != protocolio.ReadCall || !req.MulticallSafe || req.Call.To == nil || *req.Call.To != mainnetCore || req.Block.Cmp(c.snapshot.BlockNumber) != 0 {
			c.t.Fatalf("unexpected Iris read: %+v", req)
		}
		switch len(c.batches) {
		case 1:
			results[i].Data, results[i].Err = c.CallContract(ctx, req.Call, req.Block)
		case 2:
			token := common.Address{19: byte(i + 1)}
			if i >= len(c.balances) || !bytes.Equal(req.Call.Data, coreABI.PackClaimable(token, c.snapshot.Account)) {
				c.t.Fatalf("unexpected claimable read: %x", req.Call.Data)
			}
			results[i].Data = big.NewInt(c.balances[i]).FillBytes(make([]byte, 32))
		default:
			c.t.Fatal("extra Iris batch")
		}
	}
	return results, nil
}

func TestDiscoversIrisProceedsByToken(t *testing.T) {
	for _, tc := range []struct {
		name       string
		balances   [2]int64
		pinAmount  bool
		wantTokens []byte
		idleReason string
	}{
		{name: "zero", idleReason: "no Iris token has a claimable balance for account"},
		{name: "one", balances: [2]int64{0, 3}, wantTokens: []byte{2}},
		{name: "two in address order", balances: [2]int64{257, 3}, wantTokens: []byte{1, 2}},
		{name: "mask violation", balances: [2]int64{1, 0}, pinAmount: true, idleReason: "changes pinned calldata bits at byte 67"},
		{name: "mask excludes only one token", balances: [2]int64{1, 2}, pinAmount: true, wantTokens: []byte{2}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, r, tree := proceedsFixture(t, tc.pinAmount)
			chain := &proceedsChain{chainFixture: chainFixture{t: t, snapshot: s}, balances: tc.balances}
			out, err := (&Provider{chain: chain}).PrepareRecipe(t.Context(), s, r, tree, nil)
			if !slices.Equal(chain.batches, []int{5, 2}) || chain.positions != 0 {
				t.Fatalf("unexpected read batches %v or position reads %d", chain.batches, chain.positions)
			}
			if tc.idleReason != "" {
				if len(out) != 0 || !errors.Is(err, provider.ErrNotReady) || !strings.Contains(err.Error(), tc.idleReason) || !strings.Contains(err.Error(), s.Account.Hex()) {
					t.Fatalf("expected idle (%s), got %v, %v", tc.idleReason, out, err)
				}
				return
			}
			if err != nil || len(out) != len(tc.wantTokens) {
				t.Fatalf("proceeds output = %v, %v; want %d claims", out, err, len(tc.wantTokens))
			}
			for i, token := range tc.wantTokens {
				want := coreABI.PackClaim(common.Address{19: token}, big.NewInt(tc.balances[token-1]), s.Account, s.Account)
				if len(out[i].Inputs) != 0 || len(out[i].Actions) != 1 || !bytes.Equal(out[i].Actions["0:0"], want) {
					t.Fatalf("action %d = %v; want %x", i, out[i], want)
				}
				if _, _, err := recipes.Assemble(r, tree, nil, out[i].Actions, nil); err != nil {
					t.Fatal(err)
				}
			}
		})
	}
}
