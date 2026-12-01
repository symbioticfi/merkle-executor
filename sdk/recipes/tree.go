package recipes

import (
	"bytes"
	"encoding/json"
	"io"
	"os"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/parse"
)

type leafJSON struct {
	Hash     string   `json:"hash"`
	Target   string   `json:"target"`
	Value    string   `json:"value"`
	Data     string   `json:"data"`
	DataMask string   `json:"dataMask"`
	Proof    []string `json:"proof"`
}

// LoadTree accepts both the Solidity/frontend leaves artifact and the permission
// service calls artifact. Display metadata is ignored; all cryptographic data is
// verified, including unused leaves. Proofs may describe a subset of the root.
func LoadTree(path string) (*Tree, error) {
	file, err := os.Open(path)
	if err != nil {
		return nil, errors.Errorf("open tree: %w", err)
	}
	defer file.Close()
	const maxTreeBytes = 64 << 20
	data, err := io.ReadAll(io.LimitReader(file, maxTreeBytes+1))
	if err != nil {
		return nil, errors.Errorf("read tree: %w", err)
	}
	if len(data) > maxTreeBytes {
		return nil, errors.New("tree exceeds 64 MiB")
	}
	return DecodeTree(data)
}

func DecodeTree(data []byte) (*Tree, error) {
	var document struct {
		Root    string          `json:"root"`
		ChainID json.RawMessage `json:"chainId"`
		Account *string         `json:"account"`
		Leaves  *[]leafJSON     `json:"leaves"`
		Calls   *[]leafJSON     `json:"calls"`
	}
	if err := json.Unmarshal(data, &document); err != nil {
		return nil, errors.Errorf("decode tree: %w", err)
	}
	tree := new(Tree)
	var err error
	if tree.Root, err = decodeHash(document.Root); err != nil {
		return nil, errors.Errorf("tree root: %w", err)
	}
	if len(document.ChainID) > 0 && !bytes.Equal(document.ChainID, []byte("null")) {
		value := string(document.ChainID)
		if document.ChainID[0] == '"' {
			if err = json.Unmarshal(document.ChainID, &value); err != nil {
				return nil, errors.Errorf("chain ID: %w", err)
			}
		}
		tree.ChainID, err = parse.Uint256(value)
		if err != nil || tree.ChainID.Sign() == 0 {
			return nil, errors.New("invalid tree chain ID")
		}
	}
	if document.Account != nil {
		value, err := parse.Address(*document.Account)
		if err != nil {
			return nil, errors.Errorf("tree account: %w", err)
		}
		tree.Account = &value
	}
	if (document.Leaves == nil) == (document.Calls == nil) {
		return nil, errors.New("tree requires exactly one of leaves or calls")
	}
	entries := document.Leaves
	if entries == nil {
		entries = document.Calls
	}
	for index, entry := range *entries {
		leaf, err := decodeLeaf(entry)
		if err != nil {
			return nil, errors.Errorf("leaf %d: %w", index, err)
		}
		derived, err := HashLeaf(leaf)
		if err != nil {
			return nil, errors.Errorf("leaf %d: %w", index, err)
		}
		if derived != leaf.Hash {
			return nil, errors.Errorf("leaf %d hash mismatch", index)
		}
		if !Proof(tree.Root, leaf.Hash, leaf.Proof) {
			return nil, errors.Errorf("leaf %d proof does not match root", index)
		}
		tree.Leaves = append(tree.Leaves, leaf)
	}
	return tree, nil
}

func decodeLeaf(entry leafJSON) (Leaf, error) {
	var leaf Leaf
	var err error
	if leaf.Hash, err = decodeHash(entry.Hash); err != nil {
		return leaf, errors.Errorf("hash: %w", err)
	}
	if !common.IsHexAddress(entry.Target) {
		return leaf, errors.New("invalid target address")
	}
	leaf.Target = common.HexToAddress(entry.Target)
	value := entry.Value
	switch value {
	case "zero":
		value = "0"
	case "nonzero":
		// The permission hash commits only the nonzero marker, not a payable amount.
		value = "1"
	}
	if leaf.Value, err = parse.Uint256(value); err != nil || leaf.Value.BitLen() > 96 {
		return leaf, errors.New("value does not fit uint96")
	}
	if leaf.Data, err = hexutil.Decode(entry.Data); err != nil {
		return leaf, errors.Errorf("calldata: %w", err)
	}
	if leaf.DataMask, err = hexutil.Decode(entry.DataMask); err != nil {
		return leaf, errors.Errorf("data mask: %w", err)
	}
	for _, text := range entry.Proof {
		hash, err := decodeHash(text)
		if err != nil {
			return leaf, errors.Errorf("proof: %w", err)
		}
		leaf.Proof = append(leaf.Proof, hash)
	}
	return leaf, nil
}

func decodeHash(value string) (common.Hash, error) {
	data, err := hexutil.Decode(value)
	if err != nil || len(data) != 32 {
		return common.Hash{}, errors.New("expected a 32-byte hexadecimal hash")
	}
	return common.BytesToHash(data), nil
}

// permissionCheck lives for one Assemble invocation, during which the tree is read-only.
type permissionCheck struct {
	leaf     *Leaf
	maskHash common.Hash
}

// Sorted siblings have the same first pair and the same path from its parent to the root.
func (c *permissionCheck) provesSibling(leaf *Leaf) bool {
	return c != nil && c.leaf != nil && len(leaf.Proof) > 0 && len(c.leaf.Proof) > 0 &&
		leaf.Proof[0] == c.leaf.Hash && c.leaf.Proof[0] == leaf.Hash &&
		slices.Equal(leaf.Proof[1:], c.leaf.Proof[1:])
}

func (tree *Tree) lookup(hash common.Hash) (*Leaf, error) {
	return tree.lookupAfter(hash, nil)
}

func (tree *Tree) lookupAfter(hash common.Hash, previous *permissionCheck) (*Leaf, error) {
	if tree == nil {
		return nil, errors.New("permission tree required")
	}
	for i := range tree.Leaves {
		leaf := &tree.Leaves[i]
		if leaf.Hash == hash {
			derived, maskHash, err := hashLeaf(*leaf, previous)
			if err != nil {
				return nil, err
			}
			if derived != hash || (!previous.provesSibling(leaf) && !Proof(tree.Root, hash, leaf.Proof)) {
				return nil, errors.New("invalid leaf artifact")
			}
			if leaf.Value.Sign() != 0 {
				return nil, errors.New("recipe managed actions cannot carry native value")
			}
			if previous != nil {
				*previous = permissionCheck{leaf: leaf, maskHash: maskHash}
			}
			return leaf, nil
		}
	}
	return nil, errors.Errorf("leaf %s is absent from permission tree", hash)
}
