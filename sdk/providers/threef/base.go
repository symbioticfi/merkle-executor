package threef

import (
	"bytes"
	"context"
	"math/big"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/accessmanager"
	request "github.com/symbioticfi/merkle-executor/sdk/bindings/threefrequest"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

const (
	BaseChainID       = 8453
	basePortalPayload = 4 + 6*32
	basePortalGas     = 1_000_000
)

var (
	basePortal      = common.HexToAddress("0x49048044d57e1c92a77f79988d21fa8faf74e97e")
	baseUSDC        = common.HexToAddress("0x833589fcd6edb6e08f4c7c32d4f71b54bda02913")
	baseMessenger   = common.HexToAddress("0x28b5a0e9c621a5badaa536219b3a228c8168cf5d")
	baseFactory     = common.HexToAddress("0x5a5641b43fb4479ae09c97aec8588f9887e75943")
	baseAliasOffset = common.HexToAddress("0x1111000000000000000000000000000000001111").Big()

	assetSelector   = selector("asset()")
	depositSelector = selector("depositTransaction(address,uint256,uint64,bool,bytes)")
	roleSelector    = selector("hasRole(uint64,address)")
	approveSelector = selector("approve(address,uint256)")
	burnSelector    = selector("depositForBurn(uint256,uint32,bytes32,address,bytes32,uint256,uint32)")

	depositArgs = recipes.Arguments("address", "uint256", "uint64", "bool", "bytes")
	roleArgs    = recipes.Arguments("uint64", "address")
	roleResult  = recipes.Arguments("bool", "uint32")
	approveArgs = recipes.Arguments("address", "uint256")
	burnArgs    = recipes.Arguments("uint256", "uint32", "bytes32", "address", "bytes32", "uint256", "uint32")
)

type BaseReader interface {
	provider.Reader
	HeaderByNumber(context.Context, *big.Int) (*types.Header, error)
}

func selector(sig string) []byte { return crypto.Keccak256([]byte(sig))[:4] }

func basePortalDeposit(manager common.Address, payload []byte) []byte {
	return append(bytes.Clone(depositSelector), packed(depositArgs, manager, new(big.Int), uint64(basePortalGas), false, payload)...)
}

func baseRedeemTemplate(manager common.Address) []byte {
	burn := request.NewThreeFRequest().PackBurnAll(manager, manager)
	return basePortalDeposit(manager, accessmanager.NewAccessManager().PackExecute(common.Address{}, burn))
}

func baseBridgeTemplate(manager, recipient common.Address, amount *big.Int) []byte {
	executor := accessmanager.NewAccessManager()
	approval := func(value *big.Int) []byte {
		data := append(bytes.Clone(approveSelector), packed(approveArgs, baseMessenger, value)...)
		return executor.PackExecute(baseUSDC, data)
	}
	burn := append(bytes.Clone(burnSelector), packed(burnArgs, amount, uint32(0), [32]byte(common.BytesToHash(recipient[:])), baseUSDC, [32]byte{}, new(big.Int), uint32(2000))...)
	return basePortalDeposit(manager, executor.PackMulticall([][]byte{
		approval(amount), executor.PackExecute(baseMessenger, burn), approval(new(big.Int)),
	}))
}

// matchBaseAction allows only the given input-bound ABI words to vary.
func matchBaseAction(action recipes.ManagedAction, expected []byte, input uint64, offsets ...int) bool {
	data, mask := action.Leaf.Data, action.Leaf.DataMask
	if action.Leaf.Target != basePortal || action.Leaf.Value.Sign() != 0 || len(data) != len(expected) ||
		len(mask) != len(expected) || len(action.Bindings) != len(offsets) {
		return false
	}
	normalized := bytes.Clone(data)
	expectedMask := make([]byte, len(expected))
	for i, offset := range offsets {
		binding := action.Bindings[i]
		if int(binding.Offset) != offset || binding.Value.Source != recipes.Input || !binding.Value.Value.IsUint64() ||
			binding.Value.Value.Uint64() != input {
			return false
		}
		start := offset
		if input == 0 && mask[offset] == 0 {
			start += 12
		}
		clear(normalized[start : offset+32])
		for at := start; at < offset+32; at++ {
			expectedMask[at] = 255
		}
	}
	return bytes.Equal(mask, expectedMask) && bytes.Equal(normalized, expected)
}

func baseClaimAmountChecked(recipe recipes.Recipe, at uint) bool {
	if at+1 != uint(len(recipe.Steps)) {
		return false
	}
	var positive bool
	for i := range at {
		if len(recipe.Steps[i]) == 0 || recipe.Steps[i][0] != recipes.LessOrEqual {
			return false
		}
		values, err := recipes.Operands(recipe, i)
		if err != nil {
			return false
		}
		if values[0].Source == recipes.Literal && values[0].Value.Cmp(big.NewInt(1)) == 0 &&
			values[1].Source == recipes.Input && values[1].Value.Cmp(big.NewInt(1)) == 0 {
			positive = true
		}
	}
	return positive
}

func baseClaimLayout(redeem, bridge recipes.ManagedAction, recipient common.Address) (common.Address, bool) {
	if len(redeem.Leaf.Data) < 36 {
		return common.Address{}, false
	}
	manager := common.BytesToAddress(redeem.Leaf.Data[4:36])
	if manager == (common.Address{}) || !matchBaseAction(redeem, baseRedeemTemplate(manager), 0, basePortalPayload+4) {
		return common.Address{}, false
	}
	// Mark the two amount words in the otherwise fixed CCTP batch.
	marker := bytes.Repeat([]byte{0x76}, 32)
	marked := baseBridgeTemplate(manager, recipient, new(big.Int).SetBytes(marker))
	first := bytes.Index(marked, marker)
	if first < 0 {
		return common.Address{}, false
	}
	tail := first + len(marker)
	second := bytes.Index(marked[tail:], marker)
	if second < 0 || !matchBaseAction(bridge, baseBridgeTemplate(manager, recipient, new(big.Int)), 1, first, tail+second) {
		return common.Address{}, false
	}
	return manager, true
}

func baseClaimSnapshot(ctx context.Context, base BaseReader, strategy provider.Snapshot, manager common.Address) (provider.Snapshot, error) {
	head, err := base.HeaderByNumber(ctx, nil)
	if err != nil {
		return provider.Snapshot{}, errors.Errorf("pin Base claim reads: %w", err)
	}
	pin := provider.Snapshot{ChainID: big.NewInt(BaseChainID), BlockNumber: head.Number, Account: manager}
	alias := common.BigToAddress(new(big.Int).Add(strategy.Account.Big(), baseAliasOffset))
	data := append(bytes.Clone(roleSelector), packed(roleArgs, uint64(0), alias)...)
	raw, err := protocolio.CallData(ctx, base, pin, manager, data)
	if err != nil {
		return provider.Snapshot{}, err
	}
	role, err := roleResult.Unpack(raw)
	if err != nil || !role[0].(bool) || role[1].(uint32) != 0 {
		return provider.Snapshot{}, errors.New("Ethereum alias is not an immediate Base manager admin")
	}
	return pin, nil
}

func quoteBaseRedemption(ctx context.Context, base provider.Reader, snapshot provider.Snapshot, target common.Address) (*big.Int, error) {
	binding := request.NewThreeFRequest()
	data := binding.PackBurnAll(snapshot.Account, snapshot.Account)
	raw, err := base.CallContract(ctx, ethereum.CallMsg{From: snapshot.Account, To: &target, Data: data}, snapshot.BlockNumber)
	if err != nil {
		return nil, errors.Errorf("quote Base 3F redemption: %w", err)
	}
	quote, err := binding.UnpackBurnAll(raw)
	if err != nil {
		return nil, errors.Errorf("decode Base 3F redemption: %w", err)
	}
	amount := new(big.Int).Add(quote.PAssets, quote.YAssets)
	if amount.BitLen() > 256 {
		return nil, errors.New("Base 3F proceeds exceed uint256")
	}
	return amount, nil
}
