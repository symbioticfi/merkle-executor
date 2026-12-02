package recipes

import (
	"context"
	"math/big"
	"slices"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/go-errors/errors"
)

func TestProbePrefixBoundsAndCancellation(t *testing.T) {
	if err := ValidateProbePrefix(Recipe{}, 1, PrefixRuntime{}); err == nil {
		t.Fatal("out-of-program prefix accepted")
	}
	recipe := Recipe{Steps: [][]byte{step(Min, pack(t, binaryArgs, input(0), literal(10)))}}
	if err := ValidateProbePrefix(recipe, 1, PrefixRuntime{}); err == nil {
		t.Fatal("circular unresolved input accepted")
	}
	recipe = Recipe{Queries: [][]byte{pack(t, queryArgs, testTarget, []byte{1, 2, 3, 4}, []*big.Int{}, new(big.Int))}, Steps: [][]byte{step(Read, pack(t, readArgs, new(big.Int)))}}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, _, err := ProbePrefix(ctx, canceledLens{}, Snapshot{Executor: common.HexToAddress("0x22")}, recipe, 1, PrefixRuntime{}, []byte{1}, nil)
	if !errors.Is(err, context.Canceled) {
		t.Fatal("cancellation lost", err)
	}
	_, _, err = ProbePrefix(t.Context(), canceledLens{}, Snapshot{Executor: testTarget}, recipe, 1, PrefixRuntime{}, []byte{1}, nil)
	if err == nil || !strings.Contains(err.Error(), "self-query") {
		t.Fatal("self-query accepted", err)
	}
}
func TestProbeUsesAuthorizedTemplateBytes(t *testing.T) {
	leaf := Leaf{Target: testTarget, Value: new(big.Int), Data: []byte{1, 2, 3, 4, 0}, DataMask: []byte{0, 0, 0, 0, 255}}
	leaf.Hash, _ = HashLeaf(leaf)
	tree := &Tree{Root: leaf.Hash, Leaves: []Leaf{leaf}}
	recipe := Recipe{Steps: [][]byte{manageStep(t, leaf.Hash, literal(1), nil)}}
	if err := ValidateProbePrefix(recipe, 1, PrefixRuntime{Tree: tree}); err != nil {
		t.Fatal(err)
	}
}

func TestProbePrefixScopesSkippedManageStepsBeforeBoundary(t *testing.T) {
	tree := singleTree(t)
	manage := manageStep(t, tree.Root, literal(0), nil)
	numerical := step(Add, pack(t, binaryArgs, literal(3), literal(4)))
	recipe := Recipe{Steps: [][]byte{manage, numerical, manage, manage}}
	const before = 2
	for _, tc := range []struct {
		name  string
		skips []uint
		valid bool
	}{
		{"skipped at cutoff", []uint{2}, true},
		{"unordered earlier and later skips", []uint{3, 0, 2}, true},
		{"invalid earlier step", []uint{2, 1}, false},
		{"duplicate earlier skip", []uint{0, 2, 0}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			runtime := PrefixRuntime{Tree: tree, SkipSteps: slices.Clone(tc.skips)}
			preflight := ValidateProbePrefix(recipe, before, runtime)
			f := &prefixFixture{response: pack(t, probeResults, []*big.Int{literal(0), literal(7), literal(0)}, []byte{8})}
			out, witness, err := ProbePrefix(t.Context(), f, Snapshot{}, recipe, before, runtime, []byte{1}, nil)
			if !slices.Equal(runtime.SkipSteps, tc.skips) {
				t.Fatal("probe modified full-recipe skips")
			}
			if !tc.valid {
				if err == nil || preflight == nil || f.calls != 0 {
					t.Fatalf("invalid earlier skip reached probe: %v %v", preflight, err)
				}
				return
			}
			if err != nil || preflight != nil || len(witness) != 1 || witness[1].Int64() != 7 || len(out) != 1 || out[0] != 8 || f.calls != 1 {
				t.Fatalf("probe cutoff: preflight=%v live=%v witness=%v", preflight, err, witness)
			}
			probe, err := probeArgs.Unpack(f.calldata[4:])
			if err != nil {
				t.Fatal(err)
			}
			lens, err := lensArguments.Unpack(probe[0].([]byte)[4:])
			if err != nil {
				t.Fatal(err)
			}
			slots := lens[6].([][]byte)
			if len(slots) != 1 || (len(slots[0]) == 0) != slices.Contains(tc.skips, uint(0)) {
				t.Fatalf("unexpected earlier Manage runtime: %x", slots)
			}
		})
	}
}
