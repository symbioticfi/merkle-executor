// Package claims discovers settled native issuer claims before recipe execution.
package claims

import (
	"bytes"
	"context"
	"math/big"
	"strings"

	ethereum "github.com/ethereum/go-ethereum"
	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/bindings/nativeclaims"
	"github.com/symbioticfi/merkle-executor/sdk/keeper"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/providers/iris"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

var errUnsupportedEntitlement = errors.New("issuer does not support the asynchronous claim entitlement")

var contractABI = nativeclaims.NewNativeClaims().GetABI()

type Provider struct {
	chain    provider.Reader
	infinifi *InfiniFiIndex
}
type candidate struct {
	Key    string
	Target common.Address
	Data   hexutil.Bytes
	Mask   hexutil.Bytes
	method string
	args   []any
}

func NewAutomatic(deps provider.Deps) (keeper.Provider, error) {
	return NewAutomaticWithInfiniFi(deps, nil)
}

// NewAutomaticWithInfiniFi adds timestamp discovery for InfiniFi withdrawals.
// Funded USDC claims need only the chain reader.
func NewAutomaticWithInfiniFi(deps provider.Deps, index *InfiniFiIndex) (keeper.Provider, error) {
	if deps.Chain == nil {
		return nil, errors.New("native claims require chain reader")
	}
	irisClaims, err := iris.NewAutomatic(deps)
	if err != nil {
		return nil, err
	}
	return automatic{native: &Provider{chain: deps.Chain, infinifi: index}, iris: irisClaims}, nil
}

type automatic struct {
	native, iris keeper.Provider
}

func (p automatic) RecipeRequirements(s provider.Snapshot, r recipes.Recipe, t *recipes.Tree) (keeper.RecipeRequirements, error) {
	req, err := p.iris.RecipeRequirements(s, r, t)
	if err != nil || len(r.Queries) != 0 || len(req.Actions) != 0 {
		return req, err
	}
	return p.native.RecipeRequirements(s, r, t)
}

func (p automatic) PrepareRecipe(ctx context.Context, s provider.Snapshot, r recipes.Recipe, t *recipes.Tree, results map[uint]*big.Int) ([]provider.Output, error) {
	if len(r.Queries) != 0 {
		return p.iris.PrepareRecipe(ctx, s, r, t, results)
	}
	// Iris proceeds must be claimed through the ledger, not issuer request discovery.
	req, err := p.iris.RecipeRequirements(s, r, t)
	if err != nil {
		return nil, err
	}
	if len(req.Actions) != 0 {
		return p.iris.PrepareRecipe(ctx, s, r, t, results)
	}
	return p.native.PrepareRecipe(ctx, s, r, t, results)
}

// A native claim is one unconditional call with executor-supplied calldata.
func match(s provider.Snapshot, r recipes.Recipe, t *recipes.Tree) (candidate, bool, error) {
	actions, err := recipes.ManagedActions(r, t)
	if err != nil {
		return candidate{}, false, err
	}
	if len(r.Queries) != 0 || len(r.Steps) != 1 || len(actions) != 1 {
		return candidate{}, false, nil
	}
	a := actions[0]
	if len(a.Bindings) != 0 || a.Slot.Gate.Source != recipes.Literal || a.Slot.Gate.Value.Cmp(big.NewInt(1)) != 0 || len(a.Leaf.Data) < 4 {
		return candidate{}, false, nil
	}
	if a.Leaf.Target == infiniFiGateway {
		return matchInfiniFi(s, a)
	}
	m, err := contractABI.MethodById(a.Leaf.Data[:4])
	if err != nil {
		m, err = mellowABI.MethodById(a.Leaf.Data[:4])
		if err != nil {
			return candidate{}, false, nil
		}
	}
	name := m.RawName
	if name == "claimWithdrawRequest" && len(m.Inputs) == 1 {
		name = "claimWithdrawRequestForEpoch"
	}
	switch name {
	case "claim":
		if len(a.Leaf.Data) != mellowTimestampOffset+32 {
			return candidate{}, false, errors.New("Mellow claim must contain one timestamp")
		}
		if err := a.Pinned(0, mellowTimestampOffset+28); err != nil {
			return candidate{}, false, err
		}
	case "claimWithdrawal", "claimDepositRequest", "claimWithdrawRequestForEpoch", "claimWithdrawRequest", "claimInstantWithdrawRequest", "claimDepositEscrow", "claimRedeemEscrow", "claimCancelDepositRequest", "claimCancelRedeemRequest":
	case "deposit", "mint", "withdraw", "redeem":
		if err := a.Pinned(36, len(a.Leaf.Data)-36); err != nil {
			return candidate{}, false, err
		}
	default:
		return candidate{}, false, nil
	}
	if err := a.Pinned(0, 4); err != nil {
		return candidate{}, false, err
	}
	args, err := m.Inputs.Unpack(a.Leaf.Data[4:])
	if err != nil {
		return candidate{}, false, err
	}
	if name == "claim" && len(args[1].([]uint32)) != 1 {
		return candidate{}, false, errors.New("Mellow claim must contain one timestamp")
	}
	return candidate{a.Key, a.Leaf.Target, a.Leaf.Data, a.Leaf.DataMask, name, args}, true, nil
}
func (*Provider) RecipeRequirements(s provider.Snapshot, r recipes.Recipe, t *recipes.Tree) (keeper.RecipeRequirements, error) {
	c, ok, err := match(s, r, t)
	if !ok || err != nil {
		return keeper.RecipeRequirements{}, err
	}
	return keeper.RecipeRequirements{Actions: []string{c.Key}}, nil
}
func (p *Provider) PrepareRecipe(ctx context.Context, s provider.Snapshot, r recipes.Recipe, t *recipes.Tree, _ map[uint]*big.Int) ([]provider.Output, error) {
	c, ok, err := match(s, r, t)
	if err != nil {
		return nil, err
	}
	if !ok {
		return []provider.Output{{}}, nil
	}
	if err = protocolio.Snapshot(s); err != nil {
		return nil, err
	}
	if c.method == "infiniFiWithdraw" {
		return p.infiniFiWithdrawals(ctx, s, c)
	}
	ids, ready, err := p.ready(ctx, s, c)
	if err != nil {
		if errors.Is(err, errUnsupportedEntitlement) {
			return []provider.Output{{}}, nil
		}
		return nil, err
	}
	if !ready {
		return nil, errors.Errorf("%w: no settled native claims", provider.ErrNotReady)
	}

	if ids == nil {
		ids = []*big.Int{nil}
	}
	outputs, err := p.callableClaims(ctx, s, c, ids)
	if err == nil && len(outputs) == 0 {
		return nil, errors.Errorf("%w: native claims are not callable", provider.ErrNotReady)
	}
	return outputs, err
}

func (p *Provider) callableClaims(ctx context.Context, s provider.Snapshot, c candidate, ids []*big.Int) ([]provider.Output, error) {
	var outputs []provider.Output
	for _, id := range ids {
		data := bytes.Clone(c.Data)
		if id != nil {
			offset := 4
			if c.method == "claim" {
				offset = mellowTimestampOffset
			}
			if len(data) < offset+32 {
				return nil, errors.New("claim argument exceeds calldata")
			}
			id.FillBytes(data[offset : offset+32])
		}
		allowed := true
		for i := range data {
			if (data[i]^c.Data[i]) & ^c.Mask[i] != 0 {
				allowed = false
				break
			}
		}
		if !allowed {
			continue
		}
		valid, err := p.nativeReady(ctx, s, c.Target, data)
		if err != nil {
			return nil, err
		}
		if !valid {
			continue
		}

		outputs = append(outputs, provider.Output{Actions: map[string]hexutil.Bytes{c.Key: data}})
	}
	return outputs, nil
}
func (p *Provider) nativeReady(ctx context.Context, s provider.Snapshot, target common.Address, data []byte) (bool, error) {
	_, err := p.chain.CallContract(ctx, ethereum.CallMsg{From: s.Account, To: &target, Data: data}, s.BlockNumber)
	if err == nil {
		return true, nil
	}
	if isRevert(err) {
		return false, nil
	}
	return false, err
}
func isRevert(err error) bool {
	var coded interface{ ErrorCode() int }
	return (errors.As(err, &coded) && coded.ErrorCode() == 3) || strings.HasPrefix(err.Error(), "execution reverted")
}

func (p *Provider) read(ctx context.Context, s provider.Snapshot, target common.Address, name string, args ...any) ([]any, error) {
	contract := contractABI
	if name == "requestsOf" {
		contract = mellowABI
	}
	data, err := contract.Pack(name, args...)
	if err != nil {
		return nil, err
	}
	raw, err := p.chain.CallContract(ctx, ethereum.CallMsg{To: &target, Data: data}, s.BlockNumber)
	if err != nil {
		diagnostic := protocolio.Failure("read "+name, protocolio.CallFailure("eth_call", ethereum.CallMsg{To: &target, Data: data}, s.BlockNumber, err))
		if isRevert(err) {
			return nil, errors.Errorf("execution reverted: %w", diagnostic)
		}
		return nil, diagnostic
	}
	out, err := contract.Unpack(name, raw)
	if err != nil {
		return nil, errors.Errorf("decode %s: %w", name, err)
	}
	return out, nil
}
func (p *Provider) number(ctx context.Context, s provider.Snapshot, target common.Address, name string, args ...any) (*big.Int, error) {
	out, err := p.read(ctx, s, target, name, args...)
	if err != nil {
		return nil, err
	}
	if len(out) == 0 {
		return nil, errors.New("missing claim amount")
	}
	return out[0].(*big.Int), nil
}
func (p *Provider) ready(ctx context.Context, s provider.Snapshot, c candidate) ([]*big.Int, bool, error) {
	switch c.method {
	case "claimRedemption":
		return p.infiniFiRedemption(ctx, s)
	case "deposit", "mint", "withdraw", "redeem":
		entitlement := "claimableDepositRequest"
		if c.method == "withdraw" || c.method == "redeem" {
			entitlement = "claimableRedeemRequest"
		}
		amount, err := p.number(ctx, s, c.Target, entitlement, new(big.Int), s.Account)
		if err != nil {
			// Synchronous vaults share these action selectors and lack the entitlement getter.
			if isRevert(err) {
				return nil, false, errUnsupportedEntitlement
			}
			return nil, false, err
		}
		for _, arg := range c.args[1:] {
			if arg.(common.Address) != s.Account {
				return nil, false, errors.New("claim recipient or controller is not the account")
			}
		}
		if amount.Sign() == 0 {
			return nil, false, nil
		}
		getter := map[string]string{"deposit": "maxDeposit", "mint": "maxMint", "withdraw": "maxWithdraw", "redeem": "maxRedeem"}[c.method]
		amount, err = p.number(ctx, s, c.Target, getter, s.Account)
		if err != nil {
			return nil, false, errors.Errorf("read %s: %w", getter, err)
		}
		return []*big.Int{amount}, amount.Sign() > 0, nil
	case "claim":
		return p.mellow(ctx, s, c)
	case "claimWithdrawal":
		return p.noon(ctx, s, c)
	case "claimDepositRequest", "claimWithdrawRequestForEpoch":
		return p.paretoQueue(ctx, s, c)
	case "claimWithdrawRequest", "claimInstantWithdrawRequest":
		out, err := p.read(ctx, s, c.Target, "strategy")
		if err != nil {
			return nil, false, err
		}
		target := out[0].(common.Address)
		getter := "withdrawsRequests"
		if c.method == "claimInstantWithdrawRequest" {
			getter = "instantWithdrawsRequests"
		}
		amount, err := p.number(ctx, s, target, getter, s.Account)
		if err != nil {
			return nil, false, err
		}
		if c.method == "claimWithdrawRequest" {
			values, err := p.read(ctx, s, target, "apr0Users", s.Account)
			if err != nil {
				return nil, false, err
			}
			for _, i := range []int{0, 2, 3} {
				amount.Add(amount, values[i].(*big.Int))
			}
		}
		return nil, amount.Sign() > 0, nil
	case "claimDepositEscrow":
		if c.args[0].(common.Address) != s.Account {
			return nil, false, errors.New("claim recipient is not the account")
		}
		n, err := p.number(ctx, s, c.Target, "depositEscrowBalance", c.args...)
		return nil, err == nil && n.Sign() > 0, err
	case "claimRedeemEscrow":
		if c.args[0].(common.Address) != s.Account {
			return nil, false, errors.New("claim recipient is not the account")
		}
		n, err := p.number(ctx, s, c.Target, "redeemEscrowBalance", s.Account)
		return nil, err == nil && n.Sign() > 0, err
	case "claimCancelDepositRequest", "claimCancelRedeemRequest":
		getter := "claimableCancelDepositRequest"
		if c.method == "claimCancelRedeemRequest" {
			getter = "claimableCancelRedeemRequest"
		}
		n, err := p.number(ctx, s, c.Target, getter, c.args[0].(*big.Int), s.Account)
		return nil, err == nil && n.Sign() > 0, err
	default:
		return nil, false, errors.Errorf("unsupported native claim %q", c.method)
	}
}

// readAll batches one getter over argument lists at the pinned block.
func (p *Provider) readAll(ctx context.Context, s provider.Snapshot, target common.Address, name string, args [][]any) ([][]any, error) {
	requests := make([]protocolio.ReadRequest, len(args))
	for i, values := range args {
		data, err := contractABI.Pack(name, values...)
		if err != nil {
			return nil, err
		}
		requests[i] = protocolio.ContractRead(target, data, s.BlockNumber, true)
	}
	reads, err := protocolio.ReadGroup(ctx, p.chain, requests...)
	if err != nil {
		return nil, err
	}
	out := make([][]any, len(args))
	for i := range args {
		raw, err := reads.At(i).CallData()
		if err != nil {
			return nil, err
		}
		if out[i], err = contractABI.Unpack(name, raw); err != nil || len(out[i]) == 0 {
			return nil, errors.Errorf("decode %s", name)
		}
	}
	return out, nil
}

// pages yields [start, end) in bounded read-batch pages.
func pages(end *big.Int, visit func([]*big.Int) error) error {
	for start := new(big.Int); start.Cmp(end) < 0; {
		var page []*big.Int
		for ; start.Cmp(end) < 0 && len(page) < protocolio.MaxReadBatch; start.Add(start, big.NewInt(1)) {
			page = append(page, new(big.Int).Set(start))
		}
		if err := visit(page); err != nil {
			return err
		}
	}
	return nil
}

func (p *Provider) noon(ctx context.Context, s provider.Snapshot, c candidate) ([]*big.Int, bool, error) {
	count, err := p.number(ctx, s, c.Target, "getUserNextRequestId", s.Account)
	if err != nil {
		return nil, false, err
	}
	period, err := p.number(ctx, s, c.Target, "withdrawPeriod")
	if err != nil {
		return nil, false, err
	}
	var ids []*big.Int
	err = pages(count, func(page []*big.Int) error {
		args := make([][]any, len(page))
		for i, id := range page {
			args[i] = []any{s.Account, id}
		}
		values, err := p.readAll(ctx, s, c.Target, "getWithdrawalRequest", args)
		if err != nil {
			return err
		}
		for i, v := range values {
			request := *abi.ConvertType(v[0], new(nativeclaims.Struct0)).(*nativeclaims.Struct0)
			deadline := new(big.Int).Add(request.Timestamp, period)
			if request.Amount.Sign() > 0 && !request.Claimed && deadline.Cmp(new(big.Int).SetUint64(s.Timestamp)) <= 0 {
				ids = append(ids, page[i])
			}
		}
		return nil
	})
	return ids, len(ids) > 0, err
}
func (p *Provider) paretoQueue(ctx context.Context, s provider.Snapshot, c candidate) ([]*big.Int, bool, error) {
	strategy, err := p.read(ctx, s, c.Target, "strategy")
	if err != nil {
		return nil, false, err
	}
	current, err := p.number(ctx, s, strategy[0].(common.Address), "epochNumber")
	if err != nil {
		return nil, false, err
	}
	// An epoch is claimable when owned and priced, with no pending (or prefunded deposit) work.
	type filter struct {
		getter         string
		owned, nonzero bool
	}
	filters := []filter{{"userWithdrawalsEpochs", true, true}, {"epochWithdrawPrice", false, true}, {"epochPendingClaims", false, false}}
	if c.method == "claimDepositRequest" {
		filters = []filter{{"userDepositsEpochs", true, true}, {"epochPrice", false, true}, {"epochPendingDeposits", false, false}, {"epochPrefundedDeposits", false, false}}
	}
	var ids []*big.Int
	err = pages(new(big.Int).Add(current, big.NewInt(2)), func(epochs []*big.Int) error {
		for _, f := range filters {
			args := make([][]any, len(epochs))
			for i, id := range epochs {
				args[i] = []any{id}
				if f.owned {
					args[i] = []any{s.Account, id}
				}
			}
			values, err := p.readAll(ctx, s, c.Target, f.getter, args)
			if err != nil {
				return err
			}
			kept := epochs[:0]
			for i, v := range values {
				if (v[0].(*big.Int).Sign() != 0) == f.nonzero {
					kept = append(kept, epochs[i])
				}
			}
			epochs = kept
		}
		ids = append(ids, epochs...)
		return nil
	})
	return ids, len(ids) > 0, err
}
