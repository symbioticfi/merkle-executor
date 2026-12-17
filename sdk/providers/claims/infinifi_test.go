package claims

import (
	"bytes"
	"context"
	"encoding/json"
	"math/big"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

type infiniFiRead func(ethereum.CallMsg, *big.Int) ([]byte, error)

func (f infiniFiRead) CallContract(_ context.Context, m ethereum.CallMsg, b *big.Int) ([]byte, error) {
	return f(m, b)
}

func infiniFiRecipe(t *testing.T, target common.Address, data []byte, dynamic bool) (provider.Snapshot, recipes.Recipe, *recipes.Tree) {
	t.Helper()
	s, r, tree := fixture(t, "claimWithdrawal", new(big.Int))
	s.BlockHash = common.HexToHash("0x1234")
	s.Timestamp = epochOffset + 3000*604800
	leaf := &tree.Leaves[0]
	leaf.Target = target
	leaf.Data = data
	leaf.DataMask = make([]byte, len(data))
	if dynamic {
		for i := 4; i < len(data); i++ {
			leaf.DataMask[i] = 255
		}
	}
	replaceClaimLeaf(t, r, tree)
	return s, r, tree
}

func replaceClaimLeaf(t *testing.T, r recipes.Recipe, tree *recipes.Tree) {
	t.Helper()
	leaf := &tree.Leaves[0]
	prev := leaf.Hash
	var err error
	leaf.Hash, err = recipes.HashLeaf(*leaf)
	if err != nil {
		t.Fatal(err)
	}
	tree.Root = leaf.Hash
	r.Steps[0] = bytes.ReplaceAll(r.Steps[0], prev[:], leaf.Hash[:])
}

func TestInfiniFiClaimIdentity(t *testing.T) {
	p, err := NewAutomatic(provider.Deps{Chain: infiniFiRead(func(ethereum.CallMsg, *big.Int) ([]byte, error) { t.Fatal("unexpected RPC"); return nil, nil })})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name    string
		invalid bool
	}{
		{"wrong chain", false}, {"other target", false}, {"other overload", false}, {"nonzero value", true},
		{"mutable selector", true}, {"truncated", true}, {"extra argument", true}, {"conditional", false}, {"invalid proof", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, r, tree := infiniFiRecipe(t, infiniFiGateway, infiniFiABI.PackWithdraw(new(big.Int)), true)
			leaf := &tree.Leaves[0]
			switch tc.name {
			case "wrong chain":
				s.ChainID = big.NewInt(8453)
			case "other target":
				leaf.Target = redeemController
			case "other overload":
				copy(leaf.Data, crypto.Keccak256([]byte("withdraw(address,uint256)"))[:4])
			case "nonzero value":
				leaf.Value = big.NewInt(1)
			case "mutable selector":
				leaf.DataMask[0] = 255
			case "truncated":
				leaf.Data, leaf.DataMask = leaf.Data[:4], leaf.DataMask[:4]
			case "extra argument":
				copy(leaf.Data, infiniFiABI.PackClaimRedemption())
			case "conditional":
				r.Steps[0][32] = 0
			case "invalid proof":
				leaf.Proof = []common.Hash{common.HexToHash("0xaaaa")}
			}
			replaceClaimLeaf(t, r, tree)
			req, e := p.RecipeRequirements(s, r, tree)
			if (e != nil) != tc.invalid || len(req.Actions)+len(req.Inputs) != 0 {
				t.Fatalf("unexpected ownership: %+v %v", req, e)
			}
			out, e := p.PrepareRecipe(t.Context(), s, r, tree, nil)
			if (e != nil) != tc.invalid || len(out) > 0 && len(out[0].Actions) > 0 {
				t.Fatalf("unexpected output: %+v %v", out, e)
			}
		})
	}
}

func infiniFiGraph(t *testing.T, s provider.Snapshot, items []unwind, fault string) *InfiniFiIndex {
	t.Helper()
	cid := "Qm" + strings.Repeat("x", 44)
	owner := strings.ToLower(s.Account.Hex())
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var q struct {
			Query     string
			Variables struct {
				Owner, Hash, After string
				First              int
			}
		}
		if r.Method != "POST" || r.URL.Path != "/private/"+cid || json.NewDecoder(r.Body).Decode(&q) != nil ||
			q.Variables.Owner != owner || q.Variables.Hash != s.BlockHash.Hex() || q.Variables.First != 64 ||
			strings.Count(q.Query, "block: {hash: $hash}") != 2 || !strings.Contains(q.Query, "timestamp_gt: $after") {
			t.Error("unbounded, wrong-owner or unpinned subgraph request")
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		start := 0
		if q.Variables.After != "0" {
			for start < len(items) && strconv.FormatUint(items[start].timestamp, 10) != q.Variables.After {
				start++
			}
			start++
			if start > len(items) || start%64 != 0 {
				t.Error("bad cursor")
				w.WriteHeader(http.StatusBadRequest)
				return
			}
		}
		rows := []map[string]string{}
		for _, row := range items[start:min(len(items), start+64)] {
			rows = append(rows, map[string]string{"timestamp": strconv.FormatUint(row.timestamp, 10), "epochs": strconv.Itoa(int(row.epochs))})
		}
		account := map[string]any{"id": owner, "unwindCount": strconv.Itoa(len(items)), "unwinds": rows}
		meta := map[string]any{"deployment": cid, "hasIndexingErrors": false, "block": map[string]any{"hash": s.BlockHash.Hex()}}
		data := map[string]any{"infinifiAccount": account, "_meta": meta}
		reply := map[string]any{"data": data}
		switch fault {
		case "absent":
			data["infinifiAccount"] = nil
		case "missing":
			delete(data, "infinifiAccount")
		case "deployment":
			meta["deployment"] = "unknown"
		case "errors":
			reply["errors"] = []string{"private"}
		case "indexing":
			meta["hasIndexingErrors"] = true
		case "block":
			meta["block"] = nil
		case "owner":
			account["id"] = "wrong"
		case "count":
			account["unwindCount"] = "9999999999999999999"
		case "incomplete":
			account["unwinds"] = rows[:1]
		case "changed":
			if start > 0 {
				account["unwindCount"] = "64"
			}
		case "duplicate":
			if start > 0 {
				rows[0]["timestamp"] = q.Variables.After
			}
		case "future":
			rows[0]["timestamp"] = strconv.FormatUint(s.Timestamp+1, 10)
		case "zero epochs":
			rows[0]["epochs"] = "0"
		case "unavailable":
			http.Error(w, "private", http.StatusServiceUnavailable)
			return
		}
		_ = json.NewEncoder(w).Encode(reply)
	}))
	t.Cleanup(server.Close)
	idx, err := NewInfiniFiIndex(server.URL+"/private/"+cid, nil)
	if err != nil {
		t.Fatal(err)
	}
	return idx
}

func TestInfiniFiUnwindDiscovery(t *testing.T) {
	s, _, _ := infiniFiRecipe(t, infiniFiGateway, infiniFiABI.PackWithdraw(new(big.Int)), true)
	rows := make([]unwind, 1025)
	for i := range rows {
		rows[i] = unwind{s.Timestamp - 20000 + uint64(i)*12, 1}
	}
	for _, fault := range []string{"", "absent", "missing", "deployment", "errors", "indexing", "block", "owner", "count", "incomplete", "changed", "duplicate", "future", "zero epochs", "unavailable", "not configured", "unpinned"} {
		t.Run(fault, func(t *testing.T) {
			idx := infiniFiGraph(t, s, rows, fault)
			snapshot := s
			switch fault {
			case "", "absent":
				var seen int
				err := idx.visitUnwinds(t.Context(), s, func(page []unwind) (bool, error) {
					if len(page) > 64 || page[0] != rows[seen] {
						t.Fatal("wrong page boundary")
					}
					seen += len(page)
					return false, nil
				})
				if err != nil || fault == "absent" && seen != 0 || fault == "" && seen != len(rows) {
					t.Fatalf("seen=%d err=%v", seen, err)
				}
				return
			case "not configured":
				idx = nil
			case "unpinned":
				snapshot.BlockHash = common.Hash{}
			}
			err := idx.visitUnwinds(t.Context(), snapshot, func([]unwind) (bool, error) { return false, nil })
			if err == nil || errors.Is(err, provider.ErrNotReady) || strings.Contains(err.Error(), "private") {
				t.Fatalf("unavailable data mistaken for an empty account or leaked: %v", err)
			}
		})
	}
}

func TestInfiniFiMaturityAndMasks(t *testing.T) {
	for _, tc := range []struct {
		name         string
		idle, failed bool
	}{
		{"exact maturity", false, false}, {"one second early", true, false}, {"pinned id", false, false},
		{"fully slashed", true, false}, {"paused", true, false}, {"wrong controller", false, true},
		{"wrong bucket", false, true}, {"missing position", false, true}, {"balance unavailable", false, true}, {"transport", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const timestamp = epochOffset + 2998*604800 + 10
			first := big.NewInt(timestamp)
			s, r, tree := infiniFiRecipe(t, infiniFiGateway, infiniFiABI.PackWithdraw(first), tc.name != "pinned id")
			if tc.name == "one second early" {
				s.Timestamp--
			}
			idx := infiniFiGraph(t, s, []unwind{{timestamp, 1}, {timestamp + 12, 1}}, "")
			calls := 0
			reader := infiniFiRead(func(m ethereum.CallMsg, b *big.Int) ([]byte, error) {
				if b == nil || b.Cmp(s.BlockNumber) != 0 {
					t.Fatal("unpinned RPC")
				}
				if *m.To == infiniFiGateway && bytes.Equal(m.Data, infiniFiABI.PackGetAddress("lockingController")) {
					if tc.name == "wrong controller" {
						return common.LeftPadBytes(redeemController.Bytes(), 32), nil
					}
					return common.LeftPadBytes(lockingController.Bytes(), 32), nil
				}
				for _, id := range []*big.Int{first, big.NewInt(timestamp + 12)} {
					key := crypto.Keccak256Hash(common.LeftPadBytes(s.Account.Bytes(), 32), common.LeftPadBytes(id.Bytes(), 32))
					switch {
					case *m.To == unwindingModule && bytes.Equal(m.Data, infiniFiABI.PackPositions(key)):
						if tc.name == "missing position" {
							return make([]byte, 160), nil
						}
						to := uint32(3000)
						if tc.name == "wrong bucket" {
							to++
						}
						return infiniFiABI.GetABI().Methods["positions"].Outputs.Pack(big.NewInt(10), uint32(2999), to, new(big.Int), new(big.Int))
					case *m.To == unwindingModule && bytes.Equal(m.Data, infiniFiABI.PackBalanceOf(s.Account, id)):
						if tc.name == "one second early" {
							t.Fatal("immature balance queried")
						}
						if tc.name == "balance unavailable" {
							return nil, errors.New("RPC unavailable")
						}
						if tc.name == "fully slashed" {
							return make([]byte, 32), nil
						}
						return common.LeftPadBytes([]byte{1}, 32), nil
					case *m.To == infiniFiGateway && m.From == s.Account && bytes.Equal(m.Data, infiniFiABI.PackWithdraw(id)):
						calls++
						if tc.name == "paused" {
							return nil, errors.New("execution reverted")
						}
						if tc.name == "transport" {
							return nil, errors.New("transport error")
						}
						return nil, nil
					}
				}
				t.Fatalf("unexpected RPC %+v", m)
				return nil, nil
			})
			p, err := NewAutomaticWithInfiniFi(provider.Deps{Chain: reader}, idx)
			if err != nil {
				t.Fatal(err)
			}
			out, err := p.PrepareRecipe(t.Context(), s, r, tree, nil)
			if errors.Is(err, provider.ErrNotReady) != tc.idle || (err != nil) != (tc.idle || tc.failed) {
				t.Fatalf("unexpected readiness %v", err)
			}
			if err != nil {
				if len(out) != 0 {
					t.Fatal("partial result on failure")
				}
				return
			}
			want := 2
			if tc.name == "pinned id" {
				want = 1
			}
			if len(out) != want || calls != want {
				t.Fatalf("outputs %d preflights %d want %d", len(out), calls, want)
			}
			for i, output := range out {
				if output.Task != nil || len(output.Inputs) != 0 || !bytes.Equal(output.Actions["0:0"], infiniFiABI.PackWithdraw(big.NewInt(timestamp+int64(i*12)))) {
					t.Fatalf("invalid runtime %+v", output)
				}
			}
		})
	}
}

func TestInfiniFiProgressPastLargeInactivePrefix(t *testing.T) {
	s, r, tree := infiniFiRecipe(t, infiniFiGateway, infiniFiABI.PackWithdraw(new(big.Int)), true)
	rows := make([]unwind, 1025)
	for i := range rows {
		rows[i] = unwind{epochOffset + 2998*604800 + uint64(i)*12, 1}
	}
	last := new(big.Int).SetUint64(rows[len(rows)-1].timestamp)
	reader := infiniFiRead(func(m ethereum.CallMsg, _ *big.Int) ([]byte, error) {
		switch {
		case *m.To == infiniFiGateway && bytes.Equal(m.Data, infiniFiABI.PackGetAddress("lockingController")):
			return common.LeftPadBytes(lockingController.Bytes(), 32), nil
		case *m.To == unwindingModule && len(m.Data) == 36:
			return infiniFiABI.GetABI().Methods["positions"].Outputs.Pack(big.NewInt(1), uint32(2999), uint32(3000), new(big.Int), new(big.Int))
		case *m.To == unwindingModule && len(m.Data) == 68:
			if bytes.Equal(m.Data, infiniFiABI.PackBalanceOf(s.Account, last)) {
				return common.LeftPadBytes([]byte{1}, 32), nil
			}
			return make([]byte, 32), nil
		case *m.To == infiniFiGateway && m.From == s.Account && bytes.Equal(m.Data, infiniFiABI.PackWithdraw(last)):
			return nil, nil
		}
		t.Fatalf("unexpected call %+v", m)
		return nil, nil
	})
	p := &Provider{chain: reader, infinifi: infiniFiGraph(t, s, rows, "")}
	out, err := p.PrepareRecipe(t.Context(), s, r, tree, nil)
	if err != nil || len(out) != 1 || !bytes.Equal(out[0].Actions["0:0"], infiniFiABI.PackWithdraw(last)) {
		t.Fatalf("last mature claim not reached: %v %v", out, err)
	}
}

func TestInfiniFiRedemptionWithoutGraph(t *testing.T) {
	for _, mode := range []string{"pending", "partial", "malformed", "RPC failure", "paused"} {
		t.Run(mode, func(t *testing.T) {
			s, r, tree := infiniFiRecipe(t, infiniFiGateway, infiniFiABI.PackClaimRedemption(), false)
			reader := infiniFiRead(func(m ethereum.CallMsg, b *big.Int) ([]byte, error) {
				if b == nil || b.Cmp(s.BlockNumber) != 0 {
					t.Fatal("unpinned queue read")
				}
				switch {
				case *m.To == infiniFiGateway && bytes.Equal(m.Data, infiniFiABI.PackGetAddress("redeemController")):
					return common.LeftPadBytes(redeemController.Bytes(), 32), nil
				case *m.To == redeemController && bytes.Equal(m.Data, infiniFiABI.PackUserPendingClaims(s.Account)):
					switch mode {
					case "pending":
						return make([]byte, 32), nil
					case "malformed":
						return []byte{1}, nil
					case "RPC failure":
						return nil, errors.New("unavailable")
					}
					return common.LeftPadBytes([]byte{1}, 32), nil
				case *m.To == infiniFiGateway && m.From == s.Account && bytes.Equal(m.Data, infiniFiABI.PackClaimRedemption()):
					if mode == "paused" {
						return nil, errors.New("execution reverted")
					}
					if mode == "partial" {
						return nil, nil
					}
				}
				t.Fatalf("unexpected call %+v", m)
				return nil, nil
			})
			p, err := NewAutomatic(provider.Deps{Chain: reader})
			if err != nil {
				t.Fatal(err)
			}
			out, err := p.PrepareRecipe(t.Context(), s, r, tree, nil)
			if mode == "partial" {
				if err != nil || len(out) != 1 || !bytes.Equal(out[0].Actions["0:0"], infiniFiABI.PackClaimRedemption()) {
					t.Fatalf("claiming partial payment: %v %v", out, err)
				}
			} else if err == nil || len(out) != 0 || errors.Is(err, provider.ErrNotReady) != (mode == "pending" || mode == "paused") {
				t.Fatalf("readiness: %v %v", out, err)
			}
		})
	}
}
