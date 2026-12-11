package iris

import (
	"bytes"
	"context"
	"maps"
	"math/big"
	"slices"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/common/hexutil"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

var proceedsSelector = coreABI.PackClaim(common.Address{}, new(big.Int), common.Address{}, common.Address{})[:4]

func matchesProceeds(s provider.Snapshot, recipe recipes.Recipe, tree *recipes.Tree) (recipes.ManagedAction, bool, error) {
	if s.ChainID == nil || s.ChainID.Cmp(big.NewInt(1)) != 0 || s.Account == (common.Address{}) ||
		len(recipe.Queries) != 0 || len(recipe.Steps) != 1 {
		return recipes.ManagedAction{}, false, nil
	}
	actions, err := recipes.ManagedActions(recipe, tree)
	if err != nil || len(actions) != 1 {
		return recipes.ManagedAction{}, false, err
	}
	a := actions[0]
	leaf := a.Leaf
	account := common.LeftPadBytes(s.Account.Bytes(), 32)
	if len(a.Bindings) != 0 || a.Slot.Gate.Source != recipes.Literal || a.Slot.Gate.Value.Cmp(big.NewInt(1)) != 0 ||
		leaf.Target != mainnetCore || leaf.Value == nil || leaf.Value.Sign() != 0 ||
		len(leaf.Data) != 132 || !bytes.Equal(leaf.Data[:4], proceedsSelector) ||
		!bytes.Equal(leaf.Data[68:100], account) || !bytes.Equal(leaf.Data[100:132], account) ||
		a.Pinned(0, 4) != nil || a.Pinned(68, 32) != nil || a.Pinned(100, 32) != nil {
		return recipes.ManagedAction{}, false, nil
	}
	return a, true, nil
}

func (p *Provider) claimProceeds(ctx context.Context, s provider.Snapshot, action recipes.ManagedAction) ([]provider.Output, error) {
	tokens := make(map[common.Address]struct{})
	if err := p.scanLoans(ctx, s, func(loans []ownedLoan) error {
		for _, loan := range loans {
			tokens[loan.debtToken] = struct{}{}
			tokens[loan.collateralToken] = struct{}{}
		}
		return nil
	}); err != nil {
		return nil, err
	}
	ordered := slices.SortedFunc(maps.Keys(tokens), common.Address.Cmp)
	reads := make([]protocolio.ReadRequest, 0, len(ordered))
	for _, token := range ordered {
		reads = append(reads, protocolio.ContractRead(mainnetCore, coreABI.PackClaimable(token, s.Account), s.BlockNumber, true))
	}
	balances, err := protocolio.ReadGroup(ctx, p.chain, reads...)
	if err != nil {
		return nil, errors.Errorf("read Iris claimable balances for account %s: %w", s.Account, err)
	}

	leaf := action.Leaf
	var outputs []provider.Output
	var maskErr error
	for i, token := range ordered {
		raw, err := balances.At(i).CallData()
		if err != nil {
			return nil, errors.Errorf("read Iris claimable balance for token %s and account %s: %w", token, s.Account, err)
		}
		amount, err := coreABI.UnpackClaimable(raw)
		if err != nil {
			return nil, errors.Errorf("decode Iris claimable balance for token %s and account %s: %w", token, s.Account, err)
		}
		if amount.Sign() == 0 {
			continue
		}
		data := coreABI.PackClaim(token, amount, s.Account, s.Account)
		allowed := true
		for j, b := range data {
			if (b^leaf.Data[j]) & ^leaf.DataMask[j] != 0 {
				maskErr = errors.Errorf("%w: Iris claim for account %s, token %s and amount %s changes pinned calldata bits at byte %d", provider.ErrNotReady, s.Account, token, amount, j)
				allowed = false
				break
			}
		}
		if allowed {
			outputs = append(outputs, provider.Output{Actions: map[string]hexutil.Bytes{action.Key: data}})
		}
	}
	if len(outputs) > 0 {
		return outputs, nil
	}
	if maskErr != nil {
		return nil, maskErr
	}
	return nil, errors.Errorf("%w: no Iris token has a claimable balance for account %s", provider.ErrNotReady, s.Account)
}
