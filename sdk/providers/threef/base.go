package threef

import (
	"bytes"
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

const (
	BaseChainID         = 8453
	basePortalClaimWord = 4 + 6*32 + 4
	basePortalClaimSize = 4 + 8*32
	basePortalClaimGas  = 1_000_000
)

var (
	basePortal              = common.HexToAddress("0x49048044d57e1c92a77f79988d21fa8faf74e97e")
	baseUSDC                = common.HexToAddress("0x833589fcd6edb6e08f4c7c32d4f71b54bda02913")
	assetSelector           = crypto.Keccak256([]byte("asset()"))[:4]
	baseFactory             = common.HexToAddress("0x5a5641b43fb4479ae09c97aec8588f9887e75943")
	depositSelector         = crypto.Keccak256([]byte("depositTransaction(address,uint256,uint64,bool,bytes)"))[:4]
	claimAndBridgeSelector  = crypto.Keccak256([]byte("claimAndBridge(address)"))[:4]
	ethereumAccountSelector = crypto.Keccak256([]byte("ethereumAccount()"))[:4]
	depositArgs             = recipes.Arguments("address", "uint256", "uint64", "bool", "bytes")
)

type BaseReader interface {
	provider.Reader
	HeaderByNumber(context.Context, *big.Int) (*types.Header, error)
}

func baseClaimLayout(action recipes.ManagedAction) (common.Address, bool) {
	data := action.Leaf.Data
	if action.Leaf.Target != basePortal || action.Leaf.Value.Sign() != 0 ||
		len(action.Bindings) != 0 || len(data) != basePortalClaimSize ||
		len(action.Leaf.DataMask) != len(data) {
		return common.Address{}, false
	}
	manager := common.BytesToAddress(data[4:36])
	if manager == (common.Address{}) {
		return common.Address{}, false
	}
	claim := make([]byte, 36)
	copy(claim, claimAndBridgeSelector)
	expected := append(bytes.Clone(depositSelector), packed(depositArgs, manager, new(big.Int), uint64(basePortalClaimGas), false, claim)...)
	mask := action.Leaf.DataMask
	// A Solidity address occupies the last 20 bytes of its ABI word. The leaf may expose the whole word.
	start := basePortalClaimWord
	if mask[start] == 0 {
		start += 12
	}
	for i, value := range data {
		if i >= start && i < basePortalClaimWord+32 {
			if mask[i] != 255 || (i < basePortalClaimWord+12 && value != 0) {
				return common.Address{}, false
			}
		} else if value != expected[i] || mask[i] != 0 {
			return common.Address{}, false
		}
	}
	return manager, true
}

func baseClaimSnapshot(ctx context.Context, base BaseReader, ethereum provider.Snapshot, manager common.Address) (provider.Snapshot, error) {
	head, err := base.HeaderByNumber(ctx, nil)
	if err != nil {
		return provider.Snapshot{}, errors.Errorf("pin Base claim reads: %w", err)
	}
	pin := provider.Snapshot{ChainID: big.NewInt(BaseChainID), BlockNumber: head.Number, Account: manager}
	raw, err := protocolio.CallData(ctx, base, pin, manager, ethereumAccountSelector)
	if err != nil {
		return provider.Snapshot{}, err
	}
	if !bytes.Equal(raw, common.LeftPadBytes(ethereum.Account.Bytes(), 32)) {
		return provider.Snapshot{}, errors.New("Base manager is not bound to the Ethereum strategy account")
	}
	return pin, nil
}
