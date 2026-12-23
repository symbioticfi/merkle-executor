package config

import (
	"math/big"
	"strconv"
	"strings"
	"time"

	"github.com/go-errors/errors"
	"github.com/symbioticfi/merkle-executor/sdk/transaction"
	"go.yaml.in/yaml/v4"
)

// TxManager exposes deployment transaction budgets.
type TxManager struct {
	MaxFeeGwei float64 `yaml:"maxFeeGwei"`
	MaxGas     uint64  `yaml:"maxGas"`
	// TargetBaseFeeGwei holds ready work for at most MaxFeeWait while the base fee is higher.
	TargetBaseFeeGwei float64       `yaml:"targetBaseFeeGwei,omitempty"`
	MaxFeeWait        time.Duration `yaml:"maxFeeWait,omitempty"`
}

func (c *TxManager) UnmarshalYAML(node *yaml.Node) error {
	if node.Kind != yaml.MappingNode {
		return errors.New("txManager must contain transaction budgets")
	}
	for i := 0; i < len(node.Content); i += 2 {
		key, value := node.Content[i], node.Content[i+1]
		switch key.Value {
		case "maxFeeGwei", "targetBaseFeeGwei", "maxFeeWait":
		case "maxGas":
			// Enforce integer syntax before decoding so fractions and overflow fail.
			if value.Kind == yaml.AliasNode {
				value = value.Alias
			}
			if value.Tag != "!!int" {
				return errors.New("txManager.maxGas must be a uint64 integer")
			}
			if _, err := strconv.ParseUint(strings.TrimPrefix(strings.ReplaceAll(value.Value, "_", ""), "+"), 0, 64); err != nil {
				return errors.New("txManager.maxGas must be a uint64 integer")
			}
		default:
			return errors.New("unknown txManager field")
		}
	}
	type plain TxManager
	return node.Decode((*plain)(c))
}

func (c TxManager) validate(required bool) error {
	if required && c.MaxFeeGwei == 0 {
		return errors.New("txManager.maxFeeGwei must be positive in send mode")
	}
	_, err := c.SenderConfig().FeeLimitWei()
	if err != nil {
		return errors.Errorf("txManager.maxFeeGwei: %w", err)
	}
	if _, err = c.TargetBaseFeeWei(); err != nil {
		return errors.Errorf("txManager.targetBaseFeeGwei: %w", err)
	}
	if (c.TargetBaseFeeGwei != 0) != (c.MaxFeeWait != 0) {
		return errors.New("txManager.targetBaseFeeGwei and txManager.maxFeeWait must be set together")
	}
	if c.MaxFeeWait != 0 && c.MaxFeeWait < time.Minute {
		return errors.New("txManager.maxFeeWait must be at least one minute")
	}
	return nil
}

// TargetBaseFeeWei is zero when ready work is never held.
func (c TxManager) TargetBaseFeeWei() (*big.Int, error) {
	return transaction.Config{MaxFeeGwei: c.TargetBaseFeeGwei}.FeeLimitWei()
}

func (c TxManager) SenderConfig() transaction.Config {
	return transaction.Config{Confirmations: DefaultConfirmations, MaxFeeGwei: c.MaxFeeGwei, MaxGas: c.MaxGas}
}
