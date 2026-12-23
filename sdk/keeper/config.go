package keeper

import "time"

// Config identifies one committed executor and its scheduling policy.
// Name must be nonempty and unique within a Keeper.
type Config struct {
	Name, Executor, Account, RecipeHash, Tree string
	Interval                                  time.Duration
	// MinimumMove leaves an executor idle while every live move it would make is
	// smaller, in base units of the moved asset. Set it only for recipes that
	// gate each move on its amount. Zero disables it.
	MinimumMove uint64
}
