package liquidlanerfq

import (
	"bytes"
	"encoding/json"
	"math/big"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/go-errors/errors"
	erc20 "github.com/symbioticfi/merkle-executor/sdk/bindings/erc20"
	reactor "github.com/symbioticfi/merkle-executor/sdk/bindings/liquidlanereactor"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

func TestQuoteDeadlineAndExpiry(t *testing.T) {
	for _, tc := range []struct {
		name    string
		seconds int64
		ready   bool
	}{
		{name: "expired", seconds: -1},
		{name: "current block", seconds: 0, ready: true},
		{name: "one second", seconds: 1, ready: true},
		{name: "fifty-nine seconds", seconds: 59, ready: true},
		{name: "thirty minute quote with twelve second block lag", seconds: 1812, ready: true},
		{name: "one hour", seconds: 3600, ready: true},
		{name: "above one hour", seconds: 3601, ready: true},
		{name: "one day", seconds: 86400, ready: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			deadline := uint64(int64(h.s.Timestamp) + tc.seconds)
			h.option["quote"].(map[string]any)["orderInfo"].(map[string]any)["deadline"] = int64(deadline)
			h.option["signatureData"].(map[string]any)["value"].(map[string]any)["deadline"] = strconv.FormatUint(deadline, 10)
			out, err := h.p.Prepare(t.Context(), h.s)
			if !tc.ready {
				if !errors.Is(err, provider.ErrNotReady) {
					t.Fatalf("expired quote must remain idle: %v", err)
				}
				return
			}
			if err != nil {
				t.Fatal(err)
			}
			var saved prepared
			if err = json.Unmarshal(out.Data, &saved); err != nil || saved.Request.Deadline == nil || saved.Request.Deadline.Uint64() != deadline {
				t.Fatalf("selected quote deadline was not preserved: %v", err)
			}
		})
	}
}

func TestAutomaticRequiresOneAssetAuthorizationBeforeHTTP(t *testing.T) {
	snapshot := provider.Snapshot{ChainID: big.NewInt(1), Account: addr(0x22)}
	for _, token := range []common.Address{addr(0x33), addr(0x44)} {
		t.Run(token.Hex(), func(t *testing.T) {
			recipe, tree := rfqRecipe(t, snapshot, token, addr(0x66), recipes.LessOrEqual)
			p := &Automatic{}
			request, err := p.derive(snapshot, recipe, tree)
			if err != nil || request == nil || request.cfg.TokenIn != token.Hex() {
				t.Fatalf("single asset authorization rejected: %v", err)
			}
			if _, err := p.RecipeRequirements(snapshot, recipe, tree); err != nil {
				t.Fatal(err)
			}
			// Even an inactive second authorization needs a separate asset recipe.
			second := append([]byte(nil), recipe.Steps[3]...)
			clear(second[1:33])
			recipe.Steps = append(recipe.Steps, second)
			for _, prepare := range []bool{false, true} {
				if prepare {
					_, err = p.PrepareRecipe(t.Context(), snapshot, recipe, tree, nil)
				} else {
					_, err = p.RecipeRequirements(snapshot, recipe, tree)
				}
				if err == nil || !strings.Contains(err.Error(), "multiple RFQ authorizations require separate executors") {
					t.Fatalf("multiple authorizations reached HTTP: %v", err)
				}
			}
		})
	}
}

func rfqRecipe(t *testing.T, snapshot provider.Snapshot, token, buy common.Address, comparison byte) (recipes.Recipe, *recipes.Tree) {
	t.Helper()
	r := reactor.IReactorRequest{TokenIn: token, AmountIn: new(big.Int), Nonce: new(big.Int), Deadline: new(big.Int), Protocol: addr(0x55), Outputs: []reactor.IReactorOutput{{Token: buy, Amount: new(big.Int), Recipient: snapshot.Account}}}
	data, _, err := authorization(protocolio.Domain("Reactor", "1", snapshot.ChainID, addr(0x11)), r)
	if err != nil {
		t.Fatal(err)
	}
	leaf := recipes.Leaf{Target: snapshot.Account, Value: new(big.Int), Data: data, DataMask: make([]byte, len(data))}
	for _, word := range []int{2, 4, 5, 9} {
		for i := 132 + 32*word; i < 132+32*(word+1); i++ {
			leaf.DataMask[i] = 255
		}
	}
	leaf.Hash, err = recipes.HashLeaf(leaf)
	if err != nil {
		t.Fatal(err)
	}
	tree := &recipes.Tree{Root: leaf.Hash, Leaves: []recipes.Leaf{leaf}}
	pack := func(op byte, types []string, values ...any) []byte {
		args := make(abi.Arguments, len(types))
		for i, name := range types {
			typ, e := abi.NewType(name, "", nil)
			if e != nil {
				t.Fatal(e)
			}
			args[i] = abi.Argument{Type: typ}
		}
		out, e := args.Pack(values...)
		if e != nil {
			t.Fatal(e)
		}
		return append([]byte{op}, out...)
	}
	operand := func(source uint8, index int64) *big.Int {
		return new(big.Int).Or(new(big.Int).Lsh(big.NewInt(int64(source)), 216), big.NewInt(index))
	}
	bound := func(word int64, value *big.Int) *big.Int {
		return new(big.Int).Or(new(big.Int).Lsh(big.NewInt(132+32*word), 224), value)
	}
	recipe := recipes.Recipe{
		Queries: [][]byte{pack(0, []string{"address", "bytes", "uint256[]", "uint256"}, token, erc20.NewERC20().PackBalanceOf(snapshot.Account), []*big.Int{}, new(big.Int))[1:]},
		Steps: [][]byte{
			pack(recipes.Read, []string{"uint256"}, new(big.Int)),
			pack(comparison, []string{"uint256", "uint256"}, operand(recipes.Result, 0), operand(recipes.Input, 0)),
			pack(recipes.Approve, []string{"uint256", "address", "address", "bytes32"}, operand(recipes.Result, 0), token, addr(0x11), common.HexToHash("0x77")),
			pack(recipes.Manage, []string{"uint256", "bytes32[]", "uint256[][]"}, operand(recipes.Result, 0), [][32]byte{leaf.Hash}, [][]*big.Int{{bound(2, operand(recipes.Result, 0)), bound(4, operand(recipes.Input, 1)), bound(5, operand(recipes.Input, 2)), bound(9, operand(recipes.Input, 0))}}),
		},
	}
	return recipe, tree
}

func TestAutomaticSelectsQuoteMatchingExactRecipe(t *testing.T) {
	for _, mode := range []string{"binding mismatch", "consumed nonce", "malformed quote", "only mismatched quotes"} {
		t.Run(mode, func(t *testing.T) {
			h := newHarness(t)
			first := h.option
			raw, err := json.Marshal(first)
			if err != nil {
				t.Fatal(err)
			}
			var second map[string]any
			if err := json.Unmarshal(raw, &second); err != nil {
				t.Fatal(err)
			}
			const acceptedID = "22222222-3333-4333-8333-222222222222"
			second["quote"].(map[string]any)["quoteId"] = acceptedID
			setAmount := func(q map[string]any, amount string) {
				quote := q["quote"].(map[string]any)
				quote["aggregatedOutputs"].([]any)[0].(map[string]any)["amount"] = amount
				quote["orderInfo"].(map[string]any)["outputs"].([]any)[0].(map[string]any)["amount"] = amount
				q["signatureData"].(map[string]any)["value"].(map[string]any)["outputs"].([]any)[0].(map[string]any)["amount"] = amount
			}
			setAmount(first, "1001")
			setAmount(second, "1000")
			switch mode {
			case "consumed nonce":
				setAmount(first, "1000")
				h.c.usedNonce = big.NewInt(7)
				second["quote"].(map[string]any)["orderInfo"].(map[string]any)["nonce"] = "8"
				second["signatureData"].(map[string]any)["value"].(map[string]any)["nonce"] = "8"
			case "malformed quote":
				first["signatureData"].(map[string]any)["primaryType"] = "Other"
			case "only mismatched quotes":
				setAmount(second, "1002")
			}
			h.additionalQuotes = []map[string]any{second}
			endpoint, err := url.Parse(h.server.URL)
			if err != nil {
				t.Fatal(err)
			}
			client := &http.Client{Transport: requestTransport(func(r *http.Request) (*http.Response, error) {
				r = r.Clone(r.Context())
				r.URL.Scheme, r.URL.Host = endpoint.Scheme, endpoint.Host
				return h.server.Client().Transport.RoundTrip(r)
			})}
			p, err := NewAutomatic(provider.Deps{Chain: h.c, HTTP: client})
			if err != nil {
				t.Fatal(err)
			}
			r, tree := rfqRecipe(t, h.s, addr(0x33), addr(0x44), recipes.Equal)
			out, err := p.PrepareRecipe(t.Context(), h.s, r, tree, map[uint]*big.Int{0: big.NewInt(1000)})
			if mode == "malformed quote" || mode == "only mismatched quotes" {
				if err == nil || len(out) != 0 || errors.Is(err, provider.ErrNotReady) {
					t.Fatal(out, err)
				}
				return
			}
			if err != nil || len(out) != 1 || out[0].Task == nil {
				t.Fatal(out, err)
			}
			var saved prepared
			if err := json.Unmarshal(out[0].Data, &saved); err != nil || saved.QuoteID != acceptedID || out[0].Inputs[0] != "1000" || h.quotes != 1 {
				t.Fatal(saved.QuoteID, out[0].Inputs, err)
			}
		})
	}
}

func TestQuoteDecimalBoundaries(t *testing.T) {
	limit := new(big.Int).Lsh(big.NewInt(1), 256)
	maximum := new(big.Int).Sub(limit, big.NewInt(1)).String()
	for _, tc := range []struct{ wire, value string }{
		{"000", "0"}, {"000" + maximum, maximum}, {limit.String(), ""},
		{strings.Repeat("9", 79), ""}, {"+1", ""}, {"0x10", ""}, {"", ""},
	} {
		got, err := decimal(tc.wire)
		if tc.value == "" {
			if err == nil || got != nil {
				t.Fatalf("invalid decimal %q yielded %v", tc.wire, got)
			}
		} else if err != nil || got.String() != tc.value {
			t.Fatalf("decimal %q: %v, %v", tc.wire, got, err)
		}
	}
}

func TestAutomaticRejectsUnsafeRequestTemplatesBeforeHTTP(t *testing.T) {
	for _, tc := range []struct{ name, want string }{
		{"no tree", "tree"}, {"unrelated target", ""}, {"unrelated sign", ""}, {"unidentified Reactor", "unambiguous Reactor"},
		{"mutable selector", "unconstrained"}, {"changed hash plan", "Request hash plan"}, {"mutable token identity", "unconstrained"},
		{"invalid input", "noncanonical address"}, {"zero output", "zero recipe identity address"}, {"invalid protocol", "noncanonical address"},
		{"different recipient", "authenticated account"}, {"same input and output", "tokens must differ"}, {"wrong output type", "canonical Request identity"},
		{"unconstrained minimum", "minimum"}, {"missing economic result", "result"}, {"missing reader", "canonical header reads"},
		{"missing chain", "chain ID"}, {"wide chain", "chain ID"}, {"negative chain", "chain ID"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s := provider.Snapshot{ChainID: big.NewInt(1), Account: addr(0x22)}
			r, tree := rfqRecipe(t, s, addr(0x33), addr(0x44), recipes.LessOrEqual)
			leaf := &tree.Leaves[0]
			values := map[uint]*big.Int{0: big.NewInt(1000)}
			switch tc.name {
			case "unrelated target":
				leaf.Target = addr(0x88)
			case "unrelated sign":
				leaf.Data[4] ^= 1
				leaf.Data[132] ^= 1
			case "unidentified Reactor":
				leaf.Data[4] ^= 1
			case "mutable selector":
				leaf.DataMask[3] = 255
			case "changed hash plan":
				leaf.Data[len(leaf.Data)-1] = 1
			case "mutable token identity":
				leaf.DataMask[164] = 255
			case "invalid input":
				leaf.Data[164] = 1
			case "zero output":
				clear(leaf.Data[388:420])
			case "invalid protocol":
				leaf.Data[324] = 1
			case "different recipient":
				leaf.Data[483] ^= 1
			case "same input and output":
				copy(leaf.Data[388:420], leaf.Data[164:196])
			case "wrong output type":
				leaf.Data[356] ^= 1
			case "unconstrained minimum":
				r.Steps[1][0] = recipes.Max
			case "missing economic result":
				clear(values)
			case "missing chain":
				s.ChainID = nil
			case "wide chain":
				s.ChainID = new(big.Int).Lsh(big.NewInt(1), 256)
			case "negative chain":
				s.ChainID = big.NewInt(-1)
			}
			old := leaf.Hash
			var err error
			leaf.Hash, err = recipes.HashLeaf(*leaf)
			if err != nil {
				t.Fatal(err)
			}
			tree.Root = leaf.Hash
			r.Steps[3] = bytes.ReplaceAll(r.Steps[3], old[:], leaf.Hash[:])
			if tc.name == "no tree" {
				tree = nil
			}
			out, err := (&Automatic{}).PrepareRecipe(t.Context(), s, r, tree, values)
			if tc.want == "" {
				if err != nil || len(out) != 1 || out[0].Task != nil || len(out[0].Actions) != 0 {
					t.Fatalf("unrelated recipe: %+v %v", out, err)
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || len(out) != 0 {
				t.Fatalf("invalid recipe: %+v %v", out, err)
			}
		})
	}
}

func TestAutomaticRequiresReaderAndFullHashPlan(t *testing.T) {
	if _, err := NewAutomatic(provider.Deps{}); err == nil {
		t.Fatal("accepted missing chain and receipt reader")
	}
	plan := hashPlan()
	if sameHashPlan(plan[:len(plan)-1]) {
		t.Fatal("accepted truncated plan")
	}
}
