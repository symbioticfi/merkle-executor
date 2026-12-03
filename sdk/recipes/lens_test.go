package recipes

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"math/big"
	"os"
	"slices"
	"strings"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/go-errors/errors"
)

func TestLensArtifactIdentity(t *testing.T) {
	pin, err := os.ReadFile("../abi/source.json")
	if err != nil {
		t.Fatal(err)
	}
	var contracts struct{ Revision string }
	if err = json.Unmarshal(pin, &contracts); err != nil {
		t.Fatal(err)
	}
	var artifact struct {
		Compiler        string
		EVMVersion      string `json:"evmVersion"`
		SourceSHA256    string
		RuntimeSHA256   string
		RecipesRevision string
		Runtime         hexutil.Bytes
	}
	if err := json.Unmarshal(lensArtifact, &artifact); err != nil {
		t.Fatal(err)
	}
	source, err := os.ReadFile("lens/RecipePrefixLens.sol")
	if err != nil {
		t.Fatal(err)
	}
	sourceHash := sha256.Sum256(source)
	runtimeHash := sha256.Sum256(artifact.Runtime)
	if !strings.HasPrefix(artifact.Compiler, "0.8.39+") || artifact.EVMVersion != "cancun" || len(contracts.Revision) != 40 || artifact.RecipesRevision != contracts.Revision || artifact.SourceSHA256 != hex.EncodeToString(sourceHash[:]) || artifact.RuntimeSHA256 != hex.EncodeToString(runtimeHash[:]) {
		t.Fatal("lens artifact/compiler/source/runtime identity differs")
	}
}

type canceledLens struct{}

func (canceledLens) CallContract(context.Context, ethereum.CallMsg, *big.Int) ([]byte, error) {
	return nil, errors.New("unexpected read")
}
func (canceledLens) CallContractWithCode(context.Context, ethereum.CallMsg, *big.Int, []byte) ([]byte, error) {
	return nil, errors.New("untrusted RPC secret error")
}
func TestLensPreservesCancellation(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	r := Recipe{Queries: [][]byte{pack(t, queryArgs, testTarget, []byte{1, 2, 3, 4}, []*big.Int{}, big.NewInt(0))}, Steps: [][]byte{step(Read, pack(t, readArgs, big.NewInt(0)))}}
	_, err := ResolveValues(ctx, canceledLens{}, Snapshot{Executor: common.HexToAddress("0x22"), Caller: common.HexToAddress("0x33")}, r, []Value{{Source: Result, Value: big.NewInt(0)}})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("cancellation lost: %v", err)
	}
}

func TestPrefixRejectsUnresolvedInputsAndActionsBeforeRPC(t *testing.T) {
	r := Recipe{Queries: [][]byte{pack(t, queryArgs, testTarget, []byte{1, 2, 3, 4}, []*big.Int{}, big.NewInt(0))}, Steps: [][]byte{step(LessOrEqual, pack(t, binaryArgs, literal(0), input(0))), step(Read, pack(t, readArgs, big.NewInt(0)))}}
	if err := ValidatePrefix(r, []Value{{Source: Result, Value: big.NewInt(1)}}, PrefixRuntime{}); err == nil {
		t.Fatal("unknown input was guessed zero")
	}
	leaf := Leaf{Target: testTarget, Value: new(big.Int), Data: []byte{1, 2, 3, 4}, DataMask: make([]byte, 4)}
	leaf.Hash, _ = HashLeaf(leaf)
	r.Steps = [][]byte{manageStep(t, leaf.Hash, literal(1), nil), step(Read, pack(t, readArgs, big.NewInt(0)))}
	if err := ValidatePrefix(r, []Value{{Source: Result, Value: big.NewInt(1)}}, PrefixRuntime{Tree: &Tree{Root: leaf.Hash, Leaves: []Leaf{leaf}}, BlockedActions: map[string]bool{"0:0": true}}); err == nil {
		t.Fatal("unresolved earlier quote action was treated as template bytes")
	}
}

type prefixFixture struct {
	canceledLens
	response []byte
	calls    int
	calldata []byte
}

func (f *prefixFixture) CallContractWithCode(_ context.Context, m ethereum.CallMsg, _ *big.Int, _ []byte) ([]byte, error) {
	f.calls++
	f.calldata = m.Data
	return f.response, nil
}

func TestResolveStatefulPrefixWithAuthorizedInputs(t *testing.T) {
	tree := singleTree(t)
	leaf := tree.Leaves[0]
	read := step(Read, pack(t, readArgs, literal(0)))
	r := Recipe{Queries: [][]byte{pack(t, queryArgs, testTarget, []byte{1, 2, 3, 4}, []*big.Int{}, literal(0))}, Steps: [][]byte{
		step(Add, pack(t, binaryArgs, literal(2), literal(3))),
		step(Equal, pack(t, binaryArgs, input(0), result(0))),
		manageStep(t, leaf.Hash, input(0), []*big.Int{binding(36, input(1))}),
		manageStep(t, leaf.Hash, input(2), nil),
		step(Approve, pack(t, approveArgs, input(1), leaf.Target, common.HexToAddress("0x1234"), leaf.Hash)),
		read, manageStep(t, leaf.Hash, literal(1), nil),
	}}
	values := []Value{decodeValue(result(5))}
	runtime := PrefixRuntime{Tree: tree, Inputs: map[uint]string{1: "7", 2: "0"}, SkipSteps: []uint{3, 6}}
	snapshot := Snapshot{Executor: common.Address{3}, Account: common.Address{4}}
	f := &prefixFixture{response: pack(t, lensResults, []*big.Int{literal(5), literal(0), literal(0), literal(0), literal(0), literal(42), literal(0)})}
	got, err := ResolveValuesWithRuntime(t.Context(), f, snapshot, r, values, runtime)
	if err != nil || len(got) != 2 || got[0].Int64() != 5 || got[5].Int64() != 42 || f.calls != 1 {
		t.Fatal("wrong numeric witness", got, err)
	}
	args, err := lensArguments.Unpack(f.calldata[4:])
	if err != nil {
		t.Fatal(err)
	}
	known, anchors, slots := args[4].([]bool), args[5].([][]byte), args[6].([][]byte)
	if !slices.Equal(known, []bool{false, true, true}) || !bytes.Equal(anchors[0], pack(t, lensAnchorArgs, result(0))) {
		t.Fatal("wrong prefix input sources", known, anchors)
	}
	if len(slots) != 4 || len(slots[0]) == 0 || len(slots[1]) != 0 || len(slots[2]) == 0 || len(slots[3]) != 0 {
		t.Fatal("incorrect active, skipped, or trailing runtime slots", slots)
	}
	owned := map[uint]bool{1: true, 2: true}
	derived, err := AnchoredInputs(r, owned)
	if err != nil || len(derived) != 1 || !sameValue(derived[0].Expression, decodeValue(result(0))) || ResultsWitness(got)[5] != "42" {
		t.Fatal(derived, err)
	}
	if _, err = AnchoredInputs(r, nil); err == nil {
		t.Fatal("unowned input with no equality accepted")
	}
	if _, err = AnchoredInputs(Recipe{Steps: [][]byte{{255}}}, nil); err == nil {
		t.Fatal("invalid anchored recipe accepted")
	}
	for _, inputs := range []map[uint]string{{1: "-1", 2: "0"}, {1: "7", 2: "0", 3: "9"}, {1: "7"}, {2: "0"}} {
		runtime.Inputs = inputs
		if _, err = ResolveValuesWithRuntime(t.Context(), f, snapshot, r, values, runtime); err == nil || f.calls != 1 {
			t.Fatal("invalid prefix inputs reached RPC", inputs, err, f.calls)
		}
	}
	runtime.Inputs = map[uint]string{2: "0"}
	runtime.AvailableInputs = map[uint]bool{1: true}
	if err := ValidatePrefix(r, values, runtime); err != nil {
		t.Fatal("preflight must allow a declared provider input", err)
	}
	if _, err = ResolveValuesWithRuntime(t.Context(), f, snapshot, r, values, runtime); err == nil || f.calls != 1 {
		t.Fatal("unresolved provider input reached RPC", err)
	}
}

func TestPrefixAndProbeRequireCompleteNumericResults(t *testing.T) {
	r := Recipe{Steps: [][]byte{step(Add, pack(t, binaryArgs, literal(3), literal(4)))}}
	values := []Value{decodeValue(result(0))}
	for _, tc := range []struct {
		name        string
		response    []byte
		probe, good bool
	}{
		{"resolve invalid ABI", []byte{1}, false, false},
		{"resolve short results", pack(t, lensResults, []*big.Int{}), false, false},
		{"probe invalid ABI", []byte{1}, true, false},
		{"probe short results", pack(t, probeResults, []*big.Int{literal(7)}, []byte{8}), true, false},
		{"verified probe", pack(t, probeResults, []*big.Int{literal(7), literal(0)}, []byte{8}), true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &prefixFixture{response: tc.response}
			if tc.probe {
				out, witness, err := ProbePrefix(t.Context(), f, Snapshot{}, r, 1, PrefixRuntime{}, []byte{1}, []byte{9})
				if (err == nil) != tc.good || f.calls != 1 {
					t.Fatal(err, f.calls)
				}
				if tc.good && (len(out) != 1 || out[0] != 8 || len(witness) != 1 || witness[0].Int64() != 7) {
					t.Fatal("synthetic probe step leaked into witness", out, witness)
				}
			} else if _, err := ResolveValues(t.Context(), f, Snapshot{}, r, values); err == nil || f.calls != 1 {
				t.Fatal(err, f.calls)
			}
		})
	}
	f := &prefixFixture{}
	if got, err := ResolveValues(t.Context(), f, Snapshot{}, r, []Value{decodeValue(literal(3))}); err != nil || len(got) != 0 || f.calls != 0 {
		t.Fatal(got, err, f.calls)
	}
	for _, before := range []uint{1, 2} {
		if _, _, err := ProbePrefix(t.Context(), f, Snapshot{}, Recipe{Steps: [][]byte{{255}}}, before, PrefixRuntime{}, nil, nil); err == nil || f.calls != 0 {
			t.Fatal("bad probe reached RPC", before, err)
		}
	}
}

func TestStatefulPrefixRejectsMissingAuthorityAndFutureInputs(t *testing.T) {
	tree := singleTree(t)
	leaf := tree.Leaves[0]
	add := step(Add, pack(t, binaryArgs, literal(3), literal(4)))
	equal := step(Equal, pack(t, binaryArgs, input(0), result(1)))
	approve := step(Approve, pack(t, approveArgs, input(0), leaf.Target, common.HexToAddress("0x1234"), leaf.Hash))
	manage := manageStep(t, leaf.Hash, input(0), nil)
	for _, tc := range []struct {
		name    string
		steps   [][]byte
		runtime PrefixRuntime
	}{
		{"missing permission tree", [][]byte{manage, add}, PrefixRuntime{}},
		{"gate without source", [][]byte{manage, add}, PrefixRuntime{Tree: tree}},
		{"approval amount without source", [][]byte{approve, add}, PrefixRuntime{Tree: tree}},
		{"anchor depends on later result", [][]byte{manage, add, equal, add}, PrefixRuntime{Tree: tree}},
		{"approval is not skippable", [][]byte{approve, add}, PrefixRuntime{Tree: tree, Inputs: map[uint]string{0: "1"}, SkipSteps: []uint{0}}},
		{"duplicate skipped gate", [][]byte{manage, add}, PrefixRuntime{Tree: tree, Inputs: map[uint]string{0: "0"}, SkipSteps: []uint{0, 0}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := Recipe{Steps: tc.steps}
			f := &prefixFixture{}
			if _, err := ResolveValuesWithRuntime(t.Context(), f, Snapshot{}, r, []Value{decodeValue(result(int64(len(r.Steps) - 1)))}, tc.runtime); err == nil || f.calls != 0 {
				t.Fatal("invalid prefix reached lens", err, f.calls)
			}
		})
	}
	// A numeric expression with a previously anchored Input also needs its source result.
	r := Recipe{Steps: [][]byte{add, step(Equal, pack(t, binaryArgs, input(0), result(0))), step(Add, pack(t, binaryArgs, input(0), literal(2)))}}
	if err := ValidatePrefix(r, []Value{decodeValue(result(2))}, PrefixRuntime{}); err != nil {
		t.Fatal(err)
	}
	for _, large := range []Recipe{{Queries: make([][]byte, 4097)}, {Steps: make([][]byte, 4097)}} {
		if err := ValidatePrefix(large, nil, PrefixRuntime{}); err == nil || !strings.Contains(err.Error(), "resource bounds") {
			t.Fatal("oversized prefix accepted", err)
		}
	}
}

func TestResultsWitnessRejectsMalformedExecutionAndAmounts(t *testing.T) {
	call := executorABI.PackExecute(nil, [][]byte{step(Add, pack(t, binaryArgs, literal(0), literal(4)))}, nil, nil)
	returned := pack(t, executorABI.GetABI().Methods["execute"].Outputs, []*big.Int{literal(4)})
	for _, tc := range []struct {
		name           string
		call, returned []byte
		amount         string
	}{
		{"truncated call", call[:8], returned, "4"},
		{"truncated results", call, []byte{1}, "4"},
		{"noncanonical decimal", call, returned, "04"},
		{"negative amount", call, returned, "-4"},
	} {
		if err := VerifyResults(tc.call, tc.returned, map[uint]string{0: tc.amount}); err == nil {
			t.Fatal(tc.name)
		}
	}
}
