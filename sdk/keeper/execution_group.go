package keeper

import (
	"context"
	"maps"
	"time"

	"github.com/ethereum/go-ethereum/common"
	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/provider"
	"github.com/symbioticfi/merkle-executor/sdk/transaction"
)

type executionOwner struct {
	plan   ExecutionPlan
	ticket transaction.ExecutionTicket
}

// The first envelope keeps the planner's existing multicall selection. Later
// envelopes must use disjoint accounts since each is simulated independently.
func (k *Keeper) submitGroup(ctx context.Context, sender transaction.ExecutionGroupSender, candidates []Strategy, first ExecutionPlan) (*ExecutionPlan, error) {
	deadline, _ := ctx.Deadline()
	prepare, cancel := context.WithTimeout(ctx, time.Until(deadline)/2)
	defer cancel()
	plans := []ExecutionPlan{first}
	report := ExecutionPlan{Failures: make(map[string]error)}
	used := make(map[common.Address]bool)
	var planningErr error
	for {
		plan := plans[len(plans)-1]
		report.Members = append(report.Members, plan.Members...)
		maps.Copy(report.Failures, plan.Failures)
		for _, m := range plan.Members {
			used[m.Plan.Snapshot.Account] = true
		}
		if len(plans) == transaction.MaxExecutionGroup || prepare.Err() != nil {
			break
		}
		var remaining []Strategy
		for _, strategy := range candidates {
			if !used[common.HexToAddress(strategy.Config.Account)] && report.Failures[strategy.Config.Name] == nil {
				remaining = append(remaining, strategy)
			}
		}
		if len(remaining) == 0 {
			break
		}
		next, err := k.Planner.PrepareExecution(prepare, remaining)
		maps.Copy(report.Failures, next.Failures)
		if err != nil {
			if prepare.Err() == nil && !errors.Is(err, provider.ErrNotReady) {
				planningErr = err
			}
			break
		}
		if len(next.Members) == 0 {
			planningErr = errors.New("planner returned an empty execution envelope")
			break
		}
		if err = validateExecutionComposition(next, remaining); err != nil {
			planningErr = err
			break
		}
		plans = append(plans, next)
	}
	requests := make([]transaction.ExecutionRequest, len(plans))
	owners := make([]executionOwner, len(plans))
	for i, plan := range plans {
		to, data, err := plan.Transaction()
		if err != nil {
			return &report, err
		}
		owners[i].plan = freezeExecution(plan)
		requests[i] = transaction.ExecutionRequest{To: to, Data: data}
	}
	tickets, err := sender.SubmitGroup(ctx, requests)
	if err != nil {
		return &report, errors.Join(planningErr, err)
	}
	k.group = owners
	if len(tickets) != len(owners) {
		return &report, errors.New("sender returned the wrong number of execution tickets")
	}
	for i, ticket := range tickets {
		k.group[i].ticket = ticket
	}
	return &report, planningErr
}

func (k *Keeper) pollGroup(ctx context.Context, visited map[string]bool) []error {
	var failures []error
	remaining := k.group[:0]
	for _, owned := range k.group {
		for _, member := range owned.plan.Members {
			visited[member.Name] = true
		}
		if owned.ticket == nil {
			remaining = append(remaining, owned)
			continue
		}
		poll, cancel := context.WithTimeout(ctx, k.OperationTimeout)
		result, err := owned.ticket.Poll(poll)
		cancel()
		if result != nil {
			var done bool
			done, err = k.completePlan(&owned.plan, result)
			if !done {
				remaining = append(remaining, owned)
			}
		} else if owned.ticket.Busy() || (owned.ticket.Signed() && !errors.Is(err, transaction.ErrBundleExpired) && !errors.Is(err, transaction.ErrNonceConsumed)) {
			// Keep a signed ticket through ambiguous polls. A closed ticket can
			// release its owner when expiry or a confirmed competing nonce proves
			// this request can no longer land.
			remaining = append(remaining, owned)
		}
		if err != nil && !errors.Is(err, transaction.ErrBusy) {
			failures = append(failures, err)
		}
	}
	clear(k.group[len(remaining):])
	k.group = remaining
	return failures
}
