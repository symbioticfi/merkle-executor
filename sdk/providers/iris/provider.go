// Package iris prepares standalone Iris bond withdrawals and settled proceeds claims.
package iris

import (
	"context"
	"math/big"

	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/crypto"
	"github.com/go-errors/errors"
	binding "github.com/symbioticfi/merkle-executor/sdk/bindings/iris"
	"github.com/symbioticfi/merkle-executor/sdk/keeper"
	"github.com/symbioticfi/merkle-executor/sdk/protocolio"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

// Iris core d7ca766b, deployments/1.json. Only this core's CREATE sequence is supported.
var mainnetCore = common.HexToAddress("0x77310475712D7a127D694B3e9D186d9f4a423bd9")
var coreABI = binding.NewIris()

type chainReader interface {
	provider.Reader
	NonceAt(context.Context, common.Address, *big.Int) (uint64, error)
}

type Provider struct{ chain provider.Reader }

func NewAutomatic(deps provider.Deps) (keeper.Provider, error) {
	if deps.Chain == nil {
		return nil, errors.New("Iris claims require a chain reader")
	}
	return &Provider{chain: deps.Chain}, nil
}

func (*Provider) RecipeRequirements(s provider.Snapshot, recipe recipes.Recipe, tree *recipes.Tree) (keeper.RecipeRequirements, error) {
	if len(recipe.Queries) == 0 {
		action, matched, err := matchesProceeds(s, recipe, tree)
		if err != nil || !matched {
			return keeper.RecipeRequirements{}, err
		}
		return keeper.RecipeRequirements{Actions: []string{action.Key}}, nil
	}
	_, matched, err := matchesClaim(s, recipe, tree)
	if err != nil || !matched {
		return keeper.RecipeRequirements{}, err
	}
	return keeper.RecipeRequirements{Inputs: []uint{0}}, nil
}

func (p *Provider) PrepareRecipe(ctx context.Context, s provider.Snapshot, recipe recipes.Recipe, tree *recipes.Tree, _ map[uint]*big.Int) ([]provider.Output, error) {
	if len(recipe.Queries) == 0 {
		action, matched, err := matchesProceeds(s, recipe, tree)
		if err != nil {
			return nil, err
		}
		if !matched {
			return []provider.Output{{}}, nil
		}
		return p.claimProceeds(ctx, s, action)
	}
	encoding, matched, err := matchesClaim(s, recipe, tree)
	if err != nil {
		return nil, err
	}
	if !matched {
		return []provider.Output{{}}, nil
	}
	var outputs []provider.Output
	err = p.scanLoans(ctx, s, func(loans []ownedLoan) error {
		pods, err := p.completedPage(ctx, s, loans, encoding)
		if err != nil {
			return err
		}
		for _, pod := range pods {
			outputs = append(outputs, provider.Output{Inputs: map[uint]string{0: pod.Big().String()}})
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	if len(outputs) == 0 {
		return nil, errors.Errorf("%w: no Iris bonds to claim for account %s", provider.ErrNotReady, s.Account)
	}
	return outputs, nil
}

type ownedLoan struct {
	pod, debtToken, collateralToken common.Address
}

func (p *Provider) scanLoans(ctx context.Context, s provider.Snapshot, visit func([]ownedLoan) error) error {
	if err := protocolio.Snapshot(s); err != nil {
		return err
	}
	// Core starts at CREATE nonce one and creates exactly one pod per accepted loan.
	chain, ok := p.chain.(chainReader)
	if !ok {
		return errors.New("Iris claims require a pinned contract nonce reader")
	}
	count, err := chain.NonceAt(ctx, mainnetCore, s.BlockNumber)
	if err != nil {
		return errors.Errorf("read Iris core nonce at block %s: %w", s.BlockNumber, err)
	}
	if count == 0 {
		return errors.Errorf("Iris core %s has nonce 0 at block %s", mainnetCore, s.BlockNumber)
	}

	for start := uint64(1); start < count; {
		end := start + min(uint64(protocolio.MaxReadBatch), count-start)
		loans, err := p.ownedLoanPage(ctx, s, start, end)
		if err != nil {
			return err
		}
		if err := visit(loans); err != nil {
			return err
		}
		start = end
	}
	return nil
}

func (p *Provider) ownedLoanPage(ctx context.Context, s provider.Snapshot, start, end uint64) ([]ownedLoan, error) {
	reads := make([]protocolio.ReadRequest, 0, end-start)
	for nonce := start; nonce < end; nonce++ {
		pod := crypto.CreateAddress(mainnetCore, nonce)
		reads = append(reads, protocolio.ContractRead(mainnetCore, coreABI.PackGetLoan(pod), s.BlockNumber, true))
	}
	loans, err := protocolio.ReadGroup(ctx, p.chain, reads...)
	if err != nil {
		return nil, errors.Errorf("read Iris loans at CREATE nonces [%d, %d): %w", start, end, err)
	}
	owned := make([]ownedLoan, 0, len(reads))
	for nonce := start; nonce < end; nonce++ {
		raw, err := loans.At(int(nonce - start)).CallData()
		if err != nil {
			return nil, errors.Errorf("read Iris loan at CREATE nonce %d: %w", nonce, err)
		}
		loan, err := coreABI.UnpackGetLoan(raw)
		if err != nil {
			return nil, errors.Errorf("decode Iris loan at CREATE nonce %d: %w", nonce, err)
		}
		if loan.Borrower == (common.Address{}) || loan.Solver == (common.Address{}) {
			return nil, errors.Errorf("Iris loan at CREATE nonce %d has zero borrower or solver: borrower %s, solver %s", nonce, loan.Borrower, loan.Solver)
		}
		if loan.Solver == s.Account {
			owned = append(owned, ownedLoan{pod: crypto.CreateAddress(mainnetCore, nonce), debtToken: loan.DebtToken, collateralToken: loan.CollateralToken})
		}
	}
	return owned, nil
}

func (p *Provider) completedPage(ctx context.Context, s provider.Snapshot, loans []ownedLoan, encoding bondEncoding) ([]common.Address, error) {
	positionReads := make([]protocolio.ReadRequest, 0, len(loans))
	for _, loan := range loans {
		positionReads = append(positionReads, protocolio.ContractRead(mainnetCore, coreABI.PackGetPosition(loan.pod), s.BlockNumber, true))
	}
	positions, err := protocolio.ReadGroup(ctx, p.chain, positionReads...)
	if err != nil {
		return nil, errors.Errorf("read %d Iris positions: %w", len(loans), err)
	}
	var completed []common.Address
	for i, loan := range loans {
		raw, err := positions.At(i).CallData()
		if err != nil {
			return nil, errors.Errorf("read Iris position for pod %s: %w", loan.pod, err)
		}
		position, err := coreABI.UnpackGetPosition(raw)
		if err != nil {
			return nil, errors.Errorf("decode Iris position for pod %s: %w", loan.pod, err)
		}
		if position.LastUpdate == 0 {
			return nil, errors.Errorf("Iris position for pod %s has lastUpdate 0", loan.pod)
		}
		if position.Bond.Sign() > 0 && position.BondRequirement.Sign() == 0 &&
			(encoding.released || (position.Debt.Sign() == 0 && position.FixedLeg.Sign() == 0 && position.Surplus.Sign() == 0)) {
			completed = append(completed, loan.pod)
		}
	}
	return completed, nil
}
