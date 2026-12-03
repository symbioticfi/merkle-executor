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
	// BaseChainID is the Base mainnet chain ID.
	BaseChainID   = 8453
	basePortalGas = 1_000_000
	// ABI offsets for depositTransaction(..., execute(target, data)).
	portalPayload  = 4 + 6*32
	executeTarget  = portalPayload + 4
	executePayload = executeTarget + 3*32
)

type baseClaimRoute struct {
	portal, asset, messenger, factory common.Address
}

var baseClaimRoutes = map[uint64]baseClaimRoute{
	BaseChainID: {
		portal:    common.HexToAddress("0x49048044d57e1c92a77f79988d21fa8faf74e97e"),
		asset:     common.HexToAddress("0x833589fcd6edb6e08f4c7c32d4f71b54bda02913"),
		messenger: common.HexToAddress("0x28b5a0e9c621a5badaa536219b3a228c8168cf5d"),
		factory:   common.HexToAddress("0x5a5641b43fb4479ae09c97aec8588f9887e75943"),
	},
	84532: {
		portal:    common.HexToAddress("0x49f53e41452c74589e85ca1677426ba426459e85"),
		asset:     common.HexToAddress("0x4ebd6c79ce7927156f5e1ed972d55ccaa3a66ac3"),
		messenger: common.HexToAddress("0x226ca9e9c52d85ea49ab1860f7da9dcee5a210a3"),
		factory:   common.HexToAddress("0x9ea26c197be7d133eadaba6d951764f41253518a"),
	},
}

// BaseDestinationChainID returns the paired Base chain, or zero for unsupported networks.
func BaseDestinationChainID(sourceChainID uint64) uint64 {
	switch sourceChainID {
	case 1:
		return BaseChainID
	case 11155111:
		return 84532
	default:
		return 0
	}
}

var (
	baseAliasOffset = common.HexToAddress("0x1111000000000000000000000000000000001111").Big()

	assetSelector   = selector("asset()")
	depositSelector = selector("depositTransaction(address,uint256,uint64,bool,bytes)")
	executeSelector = selector("execute(address,bytes)")
	roleSelector    = selector("hasRole(uint64,address)")
	approveSelector = selector("approve(address,uint256)")
	burnSelector    = selector("depositForBurn(uint256,uint32,bytes32,address,bytes32,uint256,uint32)")

	depositArgs = recipes.Arguments("address", "uint256", "uint64", "bool", "bytes")
	executeArgs = accessmanager.NewAccessManager().GetABI().Methods["execute"].Inputs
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

// baseCall decodes one pinned portal dispatch. Only the declared argument word may vary.
func (route baseClaimRoute) baseCall(action recipes.ManagedAction, bindingOffset int, source uint8, value int64) (common.Address, common.Address, []byte, bool) {
	data := action.Leaf.Data
	if action.Leaf.Target != route.portal || action.Leaf.Value.Sign() != 0 ||
		!bytes.HasPrefix(data, depositSelector) || len(data) < bindingOffset+32 ||
		len(action.Bindings) != 1 || action.Pinned(0, bindingOffset) != nil ||
		action.Pinned(bindingOffset+32, len(data)-bindingOffset-32) != nil {
		return common.Address{}, common.Address{}, nil, false
	}
	binding, err := action.Field(bindingOffset)
	if err != nil || binding.Source != source || !binding.Value.IsInt64() || binding.Value.Int64() != value {
		return common.Address{}, common.Address{}, nil, false
	}
	maskOffset := bindingOffset
	if bindingOffset == executeTarget && action.Leaf.DataMask[bindingOffset] == 0 {
		maskOffset += 12
	}
	for i := bindingOffset; i < bindingOffset+32; i++ {
		want := byte(0)
		if i >= maskOffset {
			want = 255
		}
		if action.Leaf.DataMask[i] != want {
			return common.Address{}, common.Address{}, nil, false
		}
	}

	args, err := depositArgs.Unpack(data[4:])
	if err != nil {
		return common.Address{}, common.Address{}, nil, false
	}
	manager, payload := args[0].(common.Address), args[4].([]byte)
	if manager == (common.Address{}) || args[1].(*big.Int).Sign() != 0 ||
		args[2].(uint64) != basePortalGas || args[3].(bool) ||
		!bytes.HasPrefix(payload, executeSelector) ||
		len(data) < portalPayload+len(payload) || !bytes.Equal(data[portalPayload:portalPayload+len(payload)], payload) {
		return common.Address{}, common.Address{}, nil, false
	}
	call, err := executeArgs.Unpack(payload[4:])
	if err != nil {
		return common.Address{}, common.Address{}, nil, false
	}
	target, inner := call[0].(common.Address), call[1].([]byte)
	if len(data) < executePayload+len(inner) ||
		!bytes.Equal(data[executePayload:executePayload+len(inner)], inner) {
		return common.Address{}, common.Address{}, nil, false
	}
	return manager, target, inner, true
}

func (route baseClaimRoute) baseApproval(action recipes.ManagedAction, manager common.Address, source uint8, value int64) bool {
	to, target, data, ok := route.baseCall(action, executePayload+4+32, source, value)
	if !ok || to != manager || target != route.asset || !bytes.HasPrefix(data, approveSelector) || len(data) != 4+2*32 {
		return false
	}
	args, err := approveArgs.Unpack(data[4:])
	return err == nil && args[0].(common.Address) == route.messenger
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

func (route baseClaimRoute) baseClaimLayout(actions []recipes.ManagedAction, recipient common.Address) (common.Address, bool) {
	manager, _, data, ok := route.baseCall(actions[0], executeTarget, recipes.Input, 0)
	if !ok || !bytes.Equal(data, request.NewThreeFRequest().PackBurnAll(manager, manager)) ||
		!route.baseApproval(actions[1], manager, recipes.Input, 1) ||
		!route.baseApproval(actions[3], manager, recipes.Literal, 0) {
		return common.Address{}, false
	}
	to, target, data, ok := route.baseCall(actions[2], executePayload+4, recipes.Input, 1)
	if !ok || to != manager || target != route.messenger || !bytes.HasPrefix(data, burnSelector) || len(data) != 4+7*32 {
		return common.Address{}, false
	}
	args, err := burnArgs.Unpack(data[4:])
	if err != nil || args[1].(uint32) != 0 || args[2].([32]byte) != [32]byte(common.BytesToHash(recipient[:])) ||
		args[3].(common.Address) != route.asset || args[4].([32]byte) != [32]byte{} ||
		args[5].(*big.Int).Sign() != 0 || args[6].(uint32) != 2000 {
		return common.Address{}, false
	}
	return manager, true
}

func baseClaimSnapshot(ctx context.Context, base BaseReader, strategy provider.Snapshot, manager common.Address, chainID uint64) (provider.Snapshot, error) {
	head, err := base.HeaderByNumber(ctx, nil)
	if err != nil {
		return provider.Snapshot{}, errors.Errorf("pin Base claim reads: %w", err)
	}
	pin := provider.Snapshot{ChainID: new(big.Int).SetUint64(chainID), BlockNumber: head.Number, Account: manager}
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
