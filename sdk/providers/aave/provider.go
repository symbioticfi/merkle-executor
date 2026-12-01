// Package aave prepares capacity inputs for authenticated Aave V3 borrowing.
package aave

import (
	"bytes"
	"context"
	_ "embed"
	"encoding/binary"
	"encoding/json"
	"math/big"
	"sync"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/keeper"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

//go:embed lens/AaveBorrowProbe.json
var artifactJSON []byte

// Decode the embedded probe on first use. The immutable string gives each
// host reader its own override bytes when preparing a probe call.
var probeRuntime = sync.OnceValues(func() (string, error) { return decodeProbeRuntime(artifactJSON) })

func decodeProbeRuntime(raw []byte) (string, error) {
	var artifact struct{ Runtime hexutil.Bytes }
	if json.Unmarshal(raw, &artifact) != nil || len(artifact.Runtime) == 0 {
		return "", errors.New("invalid Aave capacity artifact")
	}
	return string(artifact.Runtime), nil
}

type Provider struct{ reader provider.Reader }
type borrow struct {
	Pool, Asset  common.Address
	Floor        *big.Int
	Before, Step uint
}

func New(reader provider.Reader) (*Provider, error) {
	if reader == nil {
		return nil, errors.New("Aave capacity requires chain reader")
	}
	return &Provider{reader: reader}, nil
}
func (p *Provider) RecipeRequirements(s provider.Snapshot, r recipes.Recipe, t *recipes.Tree) (keeper.RecipeRequirements, error) {
	b, err := derive(s, r, t)
	if err != nil {
		return keeper.RecipeRequirements{}, err
	}
	if b == nil {
		return keeper.RecipeRequirements{}, nil
	}
	return keeper.RecipeRequirements{Inputs: []uint{0}}, nil
}
func (p *Provider) PrepareRecipe(ctx context.Context, s provider.Snapshot, r recipes.Recipe, t *recipes.Tree, _ map[uint]*big.Int) ([]provider.Output, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	b, err := derive(s, r, t)
	if err != nil {
		return nil, err
	}
	if b == nil {
		return []provider.Output{{}}, nil
	}
	if s.BlockNumber == nil || !s.BlockNumber.IsUint64() {
		return nil, errors.New("Aave capacity requires pinned block")
	}
	code, err := probeRuntime()
	if err != nil {
		return nil, err
	}
	args, err := capacityArgs.Pack(b.Pool, b.Asset, s.Account, b.Floor)
	if err != nil {
		return nil, err
	}
	query := append(selector("maxBorrow(address,address,address,uint256)"), args...)
	raw, witness, err := recipes.ProbePrefix(ctx, p.reader, recipes.Snapshot{BlockNumber: s.BlockNumber.Uint64(), Executor: s.Executor, Account: s.Account, Caller: s.Caller, Sender: s.Sender}, r, b.Before, recipes.PrefixRuntime{Tree: t}, []byte(code), query)
	if err != nil {
		return nil, err
	}
	values, err := uintArgs.Unpack(raw)
	if err != nil || len(values) != 1 {
		return nil, errors.New("invalid Aave capacity reply")
	}
	out := provider.Output{Inputs: map[uint]string{0: values[0].(*big.Int).String()}, Results: recipes.ResultsWitness(witness)}
	return []provider.Output{out}, nil
}
func derive(s provider.Snapshot, r recipes.Recipe, t *recipes.Tree) (*borrow, error) {
	actions, err := recipes.ManagedActions(r, t)
	if err != nil {
		return nil, err
	}
	var found *borrow
	var allowed capacityNodes
	for _, action := range actions {
		if !bytes.HasPrefix(action.Leaf.Data, borrowSelector) {
			continue
		}
		// Verify exactly this borrow's Min dependencies once. Nodes from other
		// actions must not authorize additional consumers of the capacity input.
		var nodes capacityNodes
		candidate := false
		for _, binding := range action.Bindings {
			has, e := capacityChain(r, binding.Value, &nodes)
			if e != nil {
				return nil, e
			}
			candidate = candidate || has
		}
		if !candidate {
			continue
		}
		b, err := nativeBorrow(s, r, action)
		if err != nil {
			return nil, err
		}
		if found != nil {
			return nil, errors.New("multiple Aave capacity groups are unsupported")
		}
		found, allowed = b, nodes
	}
	if found == nil {
		return nil, nil
	}
	// Only the single direct Min operand may consume the capacity input. All
	// other Inputs retain the generic exact-source requirement.
	before := uint(len(r.Steps))
	uses := 0
	for i, step := range r.Steps {
		operands, err := recipes.Operands(r, uint(i))
		if err != nil {
			return nil, err
		}
		for _, v := range operands {
			if v.Source == recipes.Input && v.Value.Sign() == 0 {
				if step[0] != recipes.Min || allowed.get(uint(i)) != usesCapacity {
					return nil, errors.New("Aave capacity input must only feed its borrow Min chain")
				}
				uses++
				if uint(i) < before {
					before = uint(i)
				}
			}
		}
	}
	if uses != 1 {
		return nil, errors.New("Aave capacity input must have one unambiguous Min use")
	}
	found.Before = before
	for i := before; i < found.Step; i++ {
		if op := r.Steps[i][0]; op == recipes.Manage || op == recipes.Approve || op == recipes.Call {
			return nil, errors.New("Aave capacity does not support effects between sizing and borrow")
		}
	}
	if err := recipes.ValidateProbePrefix(r, before, recipes.PrefixRuntime{Tree: t}); err != nil {
		return nil, err
	}
	return found, nil
}

type membership uint8

const (
	unvisited membership = iota
	independent
	usesCapacity
)

// Short recipes use one stack-resident byte per step. Sparse references to
// larger step indices only allocate entries for Min nodes actually reached.
type capacityNodes struct {
	first [64]membership
	rest  map[uint]membership
}

func (n *capacityNodes) get(index uint) membership {
	if index < uint(len(n.first)) {
		return n.first[index]
	}
	return n.rest[index]
}

func (n *capacityNodes) set(index uint, value membership) {
	if index < uint(len(n.first)) {
		n.first[index] = value
		return
	}
	if n.rest == nil {
		n.rest = make(map[uint]membership)
	}
	n.rest[index] = value
}

func capacityChain(r recipes.Recipe, v recipes.Value, nodes *capacityNodes) (bool, error) {
	switch v.Source {
	case recipes.Input:
		return v.Value.Sign() == 0, nil
	case recipes.Result:
		if !v.Value.IsUint64() || v.Value.Uint64() >= uint64(len(r.Steps)) {
			return false, errors.New("invalid Aave amount result")
		}
		return minUsesCapacity(r, uint(v.Value.Uint64()), nodes)
	default:
		return false, nil
	}
}

// ManagedActions authenticates the recipe before this walk. Only Min is a valid
// link in the cap chain. Its two uint256 operands are static ABI words; the
// executor reads the source at byte 4 and the uint216 operand from bytes 5..31.
func minUsesCapacity(r recipes.Recipe, index uint, nodes *capacityNodes) (bool, error) {
	if known := nodes.get(index); known != unvisited {
		return known == usesCapacity, nil
	}
	step := r.Steps[index]
	if len(step) == 0 {
		return false, errors.New("empty Aave amount step")
	}
	if step[0] != recipes.Min {
		return false, nil
	}
	if len(step) < 65 {
		return false, errors.New("invalid Aave Min operands")
	}
	var has bool
	for _, offset := range [...]int{1, 33} {
		word := step[offset : offset+32]
		switch word[4] {
		case recipes.Input:
			has = has || [27]byte(word[5:]) == [27]byte{}
		case recipes.Result:
			previous := binary.BigEndian.Uint64(word[24:])
			if [19]byte(word[5:24]) != [19]byte{} || previous >= uint64(index) {
				return false, errors.New("invalid Aave amount result")
			}
			depends, err := minUsesCapacity(r, uint(previous), nodes)
			if err != nil {
				return false, err
			}
			has = has || depends
		}
	}
	value := independent
	if has {
		value = usesCapacity
	}
	nodes.set(index, value)
	return has, nil
}

// Native permissions pin the pool and every argument except the amount. The
// outer recipe must check this account's native health immediately after borrowing.
func nativeBorrow(s provider.Snapshot, r recipes.Recipe, a recipes.ManagedAction) (*borrow, error) {
	d := a.Leaf.Data
	fail := func() (*borrow, error) {
		return nil, errors.New("Aave native borrow requires pinned identity and post-borrow health floor")
	}
	if a.Leaf.Target == (common.Address{}) || a.Leaf.Value == nil || a.Leaf.Value.Sign() != 0 || len(d) != 164 || len(a.Slot.Leaves) != 1 || len(a.Bindings) != 1 || a.Bindings[0].Offset != 36 || a.Pinned(0, 36) != nil || a.Pinned(68, len(d)-68) != nil {
		return fail()
	}
	args, err := borrowArgs.Unpack(d[4:])
	if err != nil || args[0].(common.Address) == (common.Address{}) || args[2].(*big.Int).Cmp(big.NewInt(2)) != 0 || args[3].(uint16) != 0 || args[4].(common.Address) != s.Account {
		return fail()
	}
	canonical, err := borrowArgs.Pack(args...)
	if err != nil || !bytes.Equal(canonical, d[4:]) {
		return fail()
	}
	account, _ := accountArgs.Pack(s.Account)
	expected := append(selector("getUserAccountData(address)"), account...)
	healthReads := map[uint]bool{}
	var floor *big.Int
	for i := a.Step + 1; i < uint(len(r.Steps)); i++ {
		step := r.Steps[i]
		if step[0] == recipes.Manage || step[0] == recipes.Call || step[0] == recipes.Approve {
			break
		}
		if step[0] == recipes.Read {
			read, e := uintArgs.Unpack(step[1:])
			if e != nil {
				return fail()
			}
			q, e := queryArgs.Unpack(r.Queries[read[0].(*big.Int).Uint64()])
			if e != nil {
				return fail()
			}
			if q[0].(common.Address) == a.Leaf.Target && bytes.Equal(q[1].([]byte), expected) && len(q[2].([]*big.Int)) == 0 && q[3].(*big.Int).Cmp(big.NewInt(160)) == 0 {
				healthReads[i] = true
			}
		}
		if step[0] == recipes.LessOrEqual {
			check, e := recipes.Operands(r, i)
			if e != nil {
				return fail()
			}
			left, right := check[0], check[1]
			if left.Source == recipes.Literal && left.Value.Cmp(big.NewInt(1_000_000_000_000_000_000)) >= 0 && right.Source == recipes.Result && healthReads[uint(right.Value.Uint64())] && (floor == nil || left.Value.Cmp(floor) > 0) {
				floor = left.Value
			}
		}
	}
	if floor == nil {
		return fail()
	}
	if a.Bindings[0].Value.Source != recipes.Result {
		return nil, errors.New("Aave borrow amount must be a capacity-capped result")
	}
	return &borrow{Pool: a.Leaf.Target, Asset: args[0].(common.Address), Floor: floor, Step: a.Step}, nil
}

func selector(s string) []byte { return crypto.Keccak256([]byte(s))[:4] }

var (
	borrowSelector = selector("borrow(address,uint256,uint256,uint16,address)")
	queryArgs      = recipes.Arguments("address", "bytes", "uint256[]", "uint256")
	borrowArgs     = recipes.Arguments("address", "uint256", "uint256", "uint16", "address")
	accountArgs    = recipes.Arguments("address")
	capacityArgs   = recipes.Arguments("address", "address", "address", "uint256")
	uintArgs       = recipes.Arguments("uint256")
)
