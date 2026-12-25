// Code generated via abigen V2 - DO NOT EDIT.
// This file is a generated binding and any manual changes will be lost.

package strategydirectory

import (
	"bytes"
	"errors"
	"math/big"

	"github.com/ethereum/go-ethereum/accounts/abi"
	"github.com/ethereum/go-ethereum/accounts/abi/bind/v2"
	"github.com/ethereum/go-ethereum/common"
	"github.com/ethereum/go-ethereum/core/types"
)

// Reference imports to suppress errors if they are not otherwise used.
var (
	_ = bytes.Equal
	_ = errors.New
	_ = big.NewInt
	_ = common.Big1
	_ = types.BloomLookup
	_ = abi.ConvertType
)

// StrategyDirectoryMetaData contains all meta data concerning the StrategyDirectory contract.
var StrategyDirectoryMetaData = bind.MetaData{
	ABI: "[{\"type\":\"function\",\"name\":\"account\",\"inputs\":[],\"outputs\":[{\"name\":\"\",\"type\":\"address\",\"internalType\":\"address\"}],\"stateMutability\":\"view\"},{\"type\":\"function\",\"name\":\"entity\",\"inputs\":[{\"name\":\"index\",\"type\":\"uint256\",\"internalType\":\"uint256\"}],\"outputs\":[{\"name\":\"\",\"type\":\"address\",\"internalType\":\"address\"}],\"stateMutability\":\"view\"},{\"type\":\"function\",\"name\":\"isWhitelisted\",\"inputs\":[{\"name\":\"vault\",\"type\":\"address\",\"internalType\":\"address\"},{\"name\":\"adapter\",\"type\":\"address\",\"internalType\":\"address\"}],\"outputs\":[{\"name\":\"status\",\"type\":\"bool\",\"internalType\":\"bool\"}],\"stateMutability\":\"view\"},{\"type\":\"function\",\"name\":\"totalEntities\",\"inputs\":[],\"outputs\":[{\"name\":\"\",\"type\":\"uint256\",\"internalType\":\"uint256\"}],\"stateMutability\":\"view\"},{\"type\":\"function\",\"name\":\"vault\",\"inputs\":[],\"outputs\":[{\"name\":\"\",\"type\":\"address\",\"internalType\":\"address\"}],\"stateMutability\":\"view\"}]",
	ID:  "StrategyDirectory",
}

// StrategyDirectory is an auto generated Go binding around an Ethereum contract.
type StrategyDirectory struct {
	abi abi.ABI
}

// GetABI returns the ABI associated with this contract binding.
func (c *StrategyDirectory) GetABI() abi.ABI {
	return c.abi
}

// NewStrategyDirectory creates a new instance of StrategyDirectory.
func NewStrategyDirectory() *StrategyDirectory {
	parsed, err := StrategyDirectoryMetaData.ParseABI()
	if err != nil {
		panic(errors.New("invalid ABI: " + err.Error()))
	}
	return &StrategyDirectory{abi: *parsed}
}

// Instance creates a wrapper for a deployed contract instance at the given address.
// Use this to create the instance object passed to abigen v2 library functions Call, Transact, etc.
func (c *StrategyDirectory) Instance(backend bind.ContractBackend, addr common.Address) *bind.BoundContract {
	return bind.NewBoundContract(addr, c.abi, backend, backend, backend)
}

// PackAccount is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x5dab2420.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function account() view returns(address)
func (strategyDirectory *StrategyDirectory) PackAccount() []byte {
	enc, err := strategyDirectory.abi.Pack("account")
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackAccount is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x5dab2420.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function account() view returns(address)
func (strategyDirectory *StrategyDirectory) TryPackAccount() ([]byte, error) {
	return strategyDirectory.abi.Pack("account")
}

// UnpackAccount is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x5dab2420.
//
// Solidity: function account() view returns(address)
func (strategyDirectory *StrategyDirectory) UnpackAccount(data []byte) (common.Address, error) {
	out, err := strategyDirectory.abi.Unpack("account", data)
	if err != nil {
		return *new(common.Address), err
	}
	out0 := *abi.ConvertType(out[0], new(common.Address)).(*common.Address)
	return out0, nil
}

// PackEntity is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xb42ba2a2.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function entity(uint256 index) view returns(address)
func (strategyDirectory *StrategyDirectory) PackEntity(index *big.Int) []byte {
	enc, err := strategyDirectory.abi.Pack("entity", index)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackEntity is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xb42ba2a2.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function entity(uint256 index) view returns(address)
func (strategyDirectory *StrategyDirectory) TryPackEntity(index *big.Int) ([]byte, error) {
	return strategyDirectory.abi.Pack("entity", index)
}

// UnpackEntity is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0xb42ba2a2.
//
// Solidity: function entity(uint256 index) view returns(address)
func (strategyDirectory *StrategyDirectory) UnpackEntity(data []byte) (common.Address, error) {
	out, err := strategyDirectory.abi.Unpack("entity", data)
	if err != nil {
		return *new(common.Address), err
	}
	out0 := *abi.ConvertType(out[0], new(common.Address)).(*common.Address)
	return out0, nil
}

// PackIsWhitelisted is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xb6b35272.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function isWhitelisted(address vault, address adapter) view returns(bool status)
func (strategyDirectory *StrategyDirectory) PackIsWhitelisted(vault common.Address, adapter common.Address) []byte {
	enc, err := strategyDirectory.abi.Pack("isWhitelisted", vault, adapter)
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackIsWhitelisted is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xb6b35272.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function isWhitelisted(address vault, address adapter) view returns(bool status)
func (strategyDirectory *StrategyDirectory) TryPackIsWhitelisted(vault common.Address, adapter common.Address) ([]byte, error) {
	return strategyDirectory.abi.Pack("isWhitelisted", vault, adapter)
}

// UnpackIsWhitelisted is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0xb6b35272.
//
// Solidity: function isWhitelisted(address vault, address adapter) view returns(bool status)
func (strategyDirectory *StrategyDirectory) UnpackIsWhitelisted(data []byte) (bool, error) {
	out, err := strategyDirectory.abi.Unpack("isWhitelisted", data)
	if err != nil {
		return *new(bool), err
	}
	out0 := *abi.ConvertType(out[0], new(bool)).(*bool)
	return out0, nil
}

// PackTotalEntities is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x5cd8b15e.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function totalEntities() view returns(uint256)
func (strategyDirectory *StrategyDirectory) PackTotalEntities() []byte {
	enc, err := strategyDirectory.abi.Pack("totalEntities")
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackTotalEntities is the Go binding used to pack the parameters required for calling
// the contract method with ID 0x5cd8b15e.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function totalEntities() view returns(uint256)
func (strategyDirectory *StrategyDirectory) TryPackTotalEntities() ([]byte, error) {
	return strategyDirectory.abi.Pack("totalEntities")
}

// UnpackTotalEntities is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0x5cd8b15e.
//
// Solidity: function totalEntities() view returns(uint256)
func (strategyDirectory *StrategyDirectory) UnpackTotalEntities(data []byte) (*big.Int, error) {
	out, err := strategyDirectory.abi.Unpack("totalEntities", data)
	if err != nil {
		return new(big.Int), err
	}
	out0 := abi.ConvertType(out[0], new(big.Int)).(*big.Int)
	return out0, nil
}

// PackVault is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xfbfa77cf.  This method will panic if any
// invalid/nil inputs are passed.
//
// Solidity: function vault() view returns(address)
func (strategyDirectory *StrategyDirectory) PackVault() []byte {
	enc, err := strategyDirectory.abi.Pack("vault")
	if err != nil {
		panic(err)
	}
	return enc
}

// TryPackVault is the Go binding used to pack the parameters required for calling
// the contract method with ID 0xfbfa77cf.  This method will return an error
// if any inputs are invalid/nil.
//
// Solidity: function vault() view returns(address)
func (strategyDirectory *StrategyDirectory) TryPackVault() ([]byte, error) {
	return strategyDirectory.abi.Pack("vault")
}

// UnpackVault is the Go binding that unpacks the parameters returned
// from invoking the contract method with ID 0xfbfa77cf.
//
// Solidity: function vault() view returns(address)
func (strategyDirectory *StrategyDirectory) UnpackVault(data []byte) (common.Address, error) {
	out, err := strategyDirectory.abi.Unpack("vault", data)
	if err != nil {
		return *new(common.Address), err
	}
	out0 := *abi.ConvertType(out[0], new(common.Address)).(*common.Address)
	return out0, nil
}
