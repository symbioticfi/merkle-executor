package main

import (
	"context"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/go-errors/errors"
	"github.com/go-logr/logr"

	"github.com/symbioticfi/merkle-executor/internal/config"
	"github.com/symbioticfi/merkle-executor/sdk/keeper"
	"github.com/symbioticfi/merkle-executor/sdk/recipes"
)

// discoverSender derives the sending account from the one caller that the listed
// executors share. Those that are switched off name none.
func discoverSender(ctx context.Context, reader recipes.Reader, executors []common.Address) (common.Address, error) {
	identities, err := recipes.DiscoverExecutors(ctx, reader, executors)
	if err != nil {
		return common.Address{}, err
	}
	var sender common.Address
	for _, identity := range identities {
		if identity.Caller == (common.Address{}) {
			continue
		}
		if sender != (common.Address{}) && sender != identity.Caller {
			return common.Address{}, errors.New("executors require different callers; set signer.address")
		}
		sender = identity.Caller
	}
	if sender == (common.Address{}) {
		return common.Address{}, errors.New("no executor caller discovered; set signer.address")
	}
	return sender, nil
}

// automations keeps what the keeper runs in step with the chain.
type automations struct {
	discover func(context.Context) ([]recipes.Found, error)
	strategy func(recipes.Found) (keeper.Strategy, error)
	listed   map[common.Address]bool
	interval time.Duration
	log      logr.Logger
	told     func([]recipes.Found, time.Time) // Optional: takes each list that was read.

	last    []recipes.Found
	running map[common.Address]keeper.Strategy
	readAt  time.Time
	triedAt time.Time
}

// read returns the executors to run: those that meet every condition, and the
// listed ones unless they are switched off. What a listed one lacks shows as its
// own error.
func (a *automations) read(ctx context.Context) ([]keeper.Strategy, error) {
	a.triedAt = time.Now()
	operation, cancel := context.WithTimeout(ctx, config.DefaultOperationTimeout)
	defer cancel()
	list, err := a.discover(operation)
	if err != nil {
		return nil, err
	}
	running := map[common.Address]keeper.Strategy{}
	var strategies []keeper.Strategy
	for _, one := range list {
		if one.State != recipes.Runs && (one.State == recipes.Off || !a.listed[one.Target]) {
			continue
		}
		strategy, known := a.running[one.Target]
		if !known {
			if strategy, err = a.strategy(one); err != nil {
				return nil, err
			}
		}
		strategy.Caller = one.Caller
		running[one.Target] = strategy
		strategies = append(strategies, strategy)
	}
	previous := make(map[common.Address]recipes.Found, len(a.last))
	for _, one := range a.last {
		previous[one.Target] = one
	}
	for _, one := range list {
		before, known := previous[one.Target]
		// Strangers' automations aren't worth a line.
		if one.Reason != recipes.ReasonStrategy && (!known || before.State != one.State || before.Reason != one.Reason) {
			a.log.Info("automation "+string(one.State), "executor", one.Target, "account", one.Account, "caller", one.Caller, "missing", one.Reason)
		}
	}
	a.last, a.running, a.readAt = list, running, a.triedAt
	if a.told != nil {
		a.told(list, a.readAt)
	}
	return strategies, nil
}

// refresh gives the keeper the current list once per interval. While the chain
// can't be read, the last one goes on.
func (a *automations) refresh(ctx context.Context, k *keeper.Keeper) {
	if time.Since(a.triedAt) < a.interval {
		return
	}
	strategies, err := a.read(ctx)
	if err != nil {
		if ctx.Err() == nil {
			a.log.Error(err, "automations can't be read; the last list goes on", "since", a.readAt.UTC().Format(time.RFC3339))
		}
		return
	}
	k.SetStrategies(strategies)
}
