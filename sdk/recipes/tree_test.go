package recipes

import (
	"encoding/json"
	"math/big"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
)

func treeDocument(t *testing.T) map[string]any {
	t.Helper()
	tree := singleTree(t)
	leaf := tree.Leaves[0]
	return map[string]any{"root": tree.Root.Hex(), "chainId": "1", "account": common.HexToAddress("0x1234").Hex(), "calls": []any{map[string]any{"hash": leaf.Hash.Hex(), "target": leaf.Target.Hex(), "value": "zero", "data": hexutil.Encode(leaf.Data), "dataMask": hexutil.Encode(leaf.DataMask), "proof": []string{}, "description": "display-only metadata"}}}
}

func TestTreeArtifactFormatsAndMetadata(t *testing.T) {
	for _, key := range []string{"calls", "leaves"} {
		document := treeDocument(t)
		if key == "leaves" {
			document["leaves"] = document["calls"]
			delete(document, "calls")
			document["chainId"] = 1
		}
		encoded, err := json.Marshal(document)
		if err != nil {
			t.Fatal(err)
		}
		tree, err := DecodeTree(encoded)
		if err != nil {
			t.Fatal(err)
		}
		if len(tree.Leaves) != 1 || tree.ChainID.Cmp(big.NewInt(1)) != 0 || tree.Account == nil {
			t.Fatal("artifact context lost")
		}
	}
}

func TestTreeRejectsEveryInvalidLeaf(t *testing.T) {
	cases := map[string]func(map[string]any, map[string]any){
		"root":      func(d, l map[string]any) { d["root"] = "0x01" },
		"bad proof": func(d, l map[string]any) { l["proof"] = []string{common.HexToHash("0x1234").Hex()} },
		"unused corrupt leaf": func(d, l map[string]any) {
			copy := map[string]any{}
			for key, value := range l {
				copy[key] = value
			}
			copy["hash"] = common.HexToHash("0x9876").Hex()
			d["calls"] = append(d["calls"].([]any), copy)
		},
		"mask length":           func(d, l map[string]any) { l["dataMask"] = "0x" },
		"negative native value": func(d, l map[string]any) { l["value"] = "-1" },
		"overflow native value": func(d, l map[string]any) { l["value"] = new(big.Int).Lsh(big.NewInt(1), 96).String() },
		"two formats":           func(d, l map[string]any) { d["leaves"] = d["calls"] },
		"bad chain":             func(d, l map[string]any) { d["chainId"] = 0 },
		"short leaf hash":       func(d, l map[string]any) { l["hash"] = "0x01" },
		"malformed target":      func(d, l map[string]any) { l["target"] = "unknown" },
		"malformed calldata":    func(d, l map[string]any) { l["data"] = "0xz" },
		"malformed mask":        func(d, l map[string]any) { l["dataMask"] = "0xz" },
		"malformed proof word":  func(d, l map[string]any) { l["proof"] = []string{"0x0"} },
		"bad account":           func(d, l map[string]any) { d["account"] = "0x01" },
	}
	for name, mutate := range cases {
		t.Run(name, func(t *testing.T) {
			document := treeDocument(t)
			mutate(document, document["calls"].([]any)[0].(map[string]any))
			encoded, err := json.Marshal(document)
			if err != nil {
				t.Fatal(err)
			}
			if _, err = DecodeTree(encoded); err == nil {
				t.Fatal("invalid tree accepted")
			}
		})
	}
}

func TestTreeAcceptsUnusedPayableMarkerWithoutAllowingNativeExecution(t *testing.T) {
	document := treeDocument(t)
	zero := singleTree(t).Leaves[0]
	payable := zero
	payable.Value = big.NewInt(1)
	payable.Hash, _ = HashLeaf(payable)
	document["root"] = hashPair(zero.Hash, payable.Hash).Hex()
	zeroJSON := document["calls"].([]any)[0].(map[string]any)
	zeroJSON["proof"] = []string{payable.Hash.Hex()}
	payableJSON := map[string]any{}
	for key, value := range zeroJSON {
		payableJSON[key] = value
	}
	payableJSON["hash"], payableJSON["value"], payableJSON["proof"] = payable.Hash.Hex(), "nonzero", []string{zero.Hash.Hex()}
	document["calls"] = []any{zeroJSON, payableJSON}
	encoded, err := json.Marshal(document)
	if err != nil {
		t.Fatal(err)
	}
	tree, err := DecodeTree(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = tree.lookup(zero.Hash); err != nil {
		t.Fatal(err)
	}
	if _, err = tree.lookup(payable.Hash); err == nil || err.Error() != "recipe managed actions cannot carry native value" {
		t.Fatalf("payable selection must remain rejected: %v", err)
	}
}

func TestSiblingVerificationChecksTheEntireProofAndLeaf(t *testing.T) {
	first := Leaf{Target: common.Address{1}, Value: new(big.Int), Data: []byte{0xa0}, DataMask: []byte{0x0f}}
	second := Leaf{Target: common.Address{2}, Value: new(big.Int), Data: []byte{0xbf}, DataMask: []byte{0x0f}}
	first.Hash, _ = HashLeaf(first)
	second.Hash, _ = HashLeaf(second)
	upper := common.Hash{3}
	first.Proof = []common.Hash{second.Hash, upper}
	second.Proof = []common.Hash{first.Hash, upper}
	root := hashPair(hashPair(first.Hash, second.Hash), upper)
	for _, tc := range []struct {
		name   string
		change func(*Leaf)
	}{
		{"changed sibling", func(l *Leaf) { l.Proof[0][0] ^= 1 }},
		{"changed suffix", func(l *Leaf) { l.Proof[1][0] ^= 1 }},
		{"short suffix", func(l *Leaf) { l.Proof = l.Proof[:1] }},
		{"long suffix", func(l *Leaf) { l.Proof = append(l.Proof, common.Hash{}) }},
		{"changed pinned data", func(l *Leaf) { l.Data = []byte{0xcf} }},
		{"changed mask", func(l *Leaf) { l.DataMask = []byte{0x1f} }},
		{"nonzero value", func(l *Leaf) { l.Value = big.NewInt(1) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tree := &Tree{Root: root, Leaves: []Leaf{first, second}}
			var previous permissionCheck
			if _, err := tree.lookupAfter(first.Hash, &previous); err != nil {
				t.Fatal(err)
			}
			tree.Leaves[1].Proof = slices.Clone(second.Proof)
			tc.change(&tree.Leaves[1])
			if _, err := tree.lookupAfter(second.Hash, &previous); err == nil {
				t.Fatal("accepted altered sibling permission")
			}
			tree.Leaves[1] = second
			if _, err := tree.lookupAfter(second.Hash, &previous); err != nil {
				t.Fatal("failed verification affected the next valid sibling", err)
			}
		})
	}
}

func TestTreeInputFailures(t *testing.T) {
	dir := t.TempDir()
	for _, name := range []string{dir, filepath.Join(dir, "missing.json")} {
		if tree, err := LoadTree(name); err == nil || tree != nil {
			t.Fatal("unreadable tree", name, err)
		}
	}
	oversized := filepath.Join(dir, "oversized.json")
	if err := os.WriteFile(oversized, nil, 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(oversized, (64<<20)+1); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadTree(oversized); err == nil || err.Error() != "tree exceeds 64 MiB" {
		t.Fatal("oversized tree was not rejected before decoding", err)
	}
	if tree, err := DecodeTree([]byte("{")); err == nil || tree != nil {
		t.Fatal("malformed document accepted")
	}
	var tree *Tree
	if _, err := tree.lookup(common.Hash{}); err == nil {
		t.Fatal("missing tree accepted")
	}
	tree = singleTree(t)
	tree.Leaves[0].Value = nil
	if _, err := tree.lookup(tree.Leaves[0].Hash); err == nil {
		t.Fatal("unverified native value accepted")
	}
}
