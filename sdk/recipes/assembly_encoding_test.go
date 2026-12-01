package recipes

import (
	"bytes"
	"encoding/binary"
	"math"
	"math/big"
	"slices"
	"testing"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	account "github.com/symbioticfi/merkle-executor/sdk/bindings/merkleaccount"
)

func TestAssemblyEncodersMatchBindings(t *testing.T) {
	for _, tc := range []struct {
		name  string
		sizes []int
	}{
		{"empty arrays", nil},
		{"empty element", []int{0}},
		{"mixed padding and proofs", []int{1, 31, 32, 33, 63, 64, 65}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var actions []managedPayload
			var canonical []account.IMerkleAccountAction
			var inputs []*big.Int
			var recipe Recipe
			for i, size := range tc.sizes {
				data := bytes.Repeat([]byte{byte(i + 1)}, size)
				mask := bytes.Repeat([]byte{byte(0xf0 - i)}, size)
				leaf := &Leaf{Target: common.Address{byte(i + 1)}, Data: data, DataMask: mask}
				for j := range i {
					leaf.Proof = append(leaf.Proof, common.Hash{byte(i), byte(j)})
				}
				actions = append(actions, managedPayload{leaf: leaf, data: data})
				canonical = append(canonical, account.IMerkleAccountAction{
					Target: leaf.Target, Value: new(big.Int), Data: data, DataMask: mask, Proof: rawHashes(leaf.Proof),
				})
				inputs = append(inputs, new(big.Int).Lsh(big.NewInt(1), uint(255-i)))
				recipe.Steps = append(recipe.Steps, data)
				recipe.Queries = append(recipe.Queries, mask)
			}
			managed, err := packManaged(actions)
			if err != nil || !bytes.Equal(managed, accountABI.PackManage(canonical)[4:]) {
				t.Fatalf("managed action encoding differs from the generated binding: %v", err)
			}
			runtime := [][]byte{nil, managed}
			got, err := packExecution(recipe, inputs, runtime)
			if err != nil || !bytes.Equal(got, executorABI.PackExecute(recipe.Queries, recipe.Steps, inputs, runtime)) {
				t.Fatalf("execution encoding differs from the generated binding: %v", err)
			}
		})
	}
}

func TestInstructionWordDecodingMatchesABI(t *testing.T) {
	full := new(big.Int).Sub(new(big.Int).Lsh(big.NewInt(1), 216), big.NewInt(1))
	leaves := [][32]byte{{0xaa}, {0xbb}}
	words := [][]*big.Int{{binding(4, full), binding(36, input(1))}, {}}
	encoded := pack(t, manageArgs, literal(7), leaves, words)
	// Shift both dynamic tails by a byte. Solidity's pointer-based ABI accepts
	// noncanonical offsets and trailing bytes while the commitment covers them.
	unaligned := slices.Insert(bytes.Clone(encoded), 96, 0xf0)
	for _, head := range []int{32, 64} {
		putSize(unaligned[head:], int(binary.BigEndian.Uint64(encoded[head+24:head+32]))+1)
	}
	malformed := func(at int) []byte {
		data := bytes.Clone(encoded)
		data[at] = 0x80
		return data
	}
	rows := int(binary.BigEndian.Uint64(encoded[88:96]))
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"canonical", encoded},
		{"unaligned and trailing", append(unaligned, 0xab, 0xcd)},
		{"short head", encoded[:31]},
		{"truncated bindings", encoded[:len(encoded)-1]},
		{"leaf offset", malformed(32)},
		{"binding row count", malformed(rows)},
		{"binding row offset", malformed(rows + 32)},
		{"binding length", malformed(rows + 32 + len(words)*32)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, refErr := manageArgs.Unpack(tc.data)
			var got RuntimeSlot
			err := decodeManageSlot(tc.data, &got)
			if (refErr == nil) != (err == nil) {
				t.Fatalf("binding decoder error %v, instruction decoder error %v", refErr, err)
			}
			if err != nil {
				return
			}
			if !sameValue(got.Gate, decodeValue(ref[0].(*big.Int))) {
				t.Fatal("gate differs from canonical decoder")
			}
			for i, hash := range ref[1].([][32]byte) {
				if got.Leaves[i] != hash {
					t.Fatalf("leaf %d differs", i)
				}
				for j, word := range ref[2].([][]*big.Int)[i] {
					b := got.Bindings[i][j]
					if b.Offset != uint32(new(big.Int).Rsh(word, 224).Uint64()) || !sameValue(b.Value, decodeValue(word)) {
						t.Fatalf("binding %d/%d differs", i, j)
					}
				}
			}
		})
	}
}

func TestCallBindingInspectionMatchesABIBounds(t *testing.T) {
	payload := pack(t, queryArgs, common.Address{1}, make([]byte, 36), []*big.Int{binding(4, input(3))}, big.NewInt(32))
	for _, tc := range []struct {
		name string
		data []byte
	}{
		{"valid query", payload},
		{"truncated head", payload[:96]},
		{"truncated binding", payload[:len(payload)-1]},
		{"invalid bytes offset", append(bytes.Repeat([]byte{0xff}, 64), payload[64:]...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ref, refErr := queryArgs.Unpack(tc.data)
			var values []Value
			err := inspectCallBindings(tc.data, 4, func(v Value) error {
				values = append(values, v)
				return nil
			})
			if (refErr == nil) != (err == nil) {
				t.Fatalf("binding decoder error %v, instruction decoder error %v", refErr, err)
			}
			if err == nil && (len(values) != 1 || !sameValue(values[0], decodeValue(ref[2].([]*big.Int)[0]))) {
				t.Fatal("query binding lost")
			}
		})
	}
}

func TestLeafHashMatchesABIPreimage(t *testing.T) {
	args := Arguments("address", "bytes1", "bytes32", "bytes32")
	for _, native := range []*big.Int{new(big.Int), new(big.Int).Lsh(big.NewInt(1), 95)} {
		leaf := Leaf{Target: common.HexToAddress("0xabcd"), Value: native, Data: []byte{0x12, 0xde, 0xf1}, DataMask: []byte{0, 0x0f, 0xff}}
		marker := [1]byte{}
		if native.Sign() != 0 {
			marker[0] = 0xff
		}
		encoded := pack(t, args, leaf.Target, marker, crypto.Keccak256Hash(leaf.DataMask), crypto.Keccak256Hash([]byte{0x12, 0xd0, 0}))
		expected := crypto.Keccak256Hash(crypto.Keccak256(encoded))
		if got, err := HashLeaf(leaf); got != expected || err != nil {
			t.Fatalf("native %s: got %x, expected %x: %v", native, got, expected, err)
		}
	}
}

func TestAssemblySizeBounds(t *testing.T) {
	total := math.MaxInt - 1
	if !addSize(&total, 1) || total != math.MaxInt || addSize(&total, 1) || total != math.MaxInt {
		t.Fatal("size computation wrapped beyond addressable memory")
	}
}
