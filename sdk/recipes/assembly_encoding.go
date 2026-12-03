package recipes

import (
	"encoding/binary"
	"math"
	"math/big"

	"github.com/go-errors/errors"
)

// These two encoders only write the concrete ABI layouts used in the assembly
// hot path. The vendored binding supplies the selector. Instructions are opaque
// bytes, including any trailing data authenticated by the recipe commitment.
const abiWord = 32

func putSize(word []byte, n int) {
	binary.BigEndian.PutUint64(word[24:32], uint64(n))
}

func paddedBytes(n int) uint64 {
	return (uint64(n) + 31) &^ 31
}

func addSize(total *int, n uint64) bool {
	if n > uint64(math.MaxInt-*total) {
		return false
	}
	*total += int(n)
	return true
}

// putBytes writes bytes to a fresh zero-filled buffer, including its ABI length.
func putBytes(dst, data []byte) int {
	putSize(dst, len(data))
	copy(dst[abiWord:], data)
	return abiWord + int(paddedBytes(len(data)))
}

func putBytesArray(dst []byte, items [][]byte) {
	putSize(dst, len(items))
	elements := dst[abiWord:]
	tail := abiWord * len(items)
	for i, item := range items {
		putSize(elements[i*abiWord:], tail)
		tail += putBytes(elements[tail:], item)
	}
}

func packExecution(recipe Recipe, inputs []*big.Int, runtime [][]byte) ([]byte, error) {
	arrays := [4][][]byte{recipe.Queries, recipe.Steps, nil, runtime}
	var offsets [4]int
	total := 4 + 4*abiWord
	for i, array := range arrays {
		offsets[i] = total - 4
		count := len(array)
		if i == 2 {
			count = len(inputs)
		}
		if count >= math.MaxInt/abiWord || !addSize(&total, uint64(1+count)*abiWord) {
			return nil, errors.New("execute arguments exceed addressable memory")
		}
		for _, item := range array {
			if !addSize(&total, abiWord+paddedBytes(len(item))) {
				return nil, errors.New("execute byte array exceeds addressable memory")
			}
		}
	}
	encoded := make([]byte, total)
	copy(encoded[:4], executorABI.GetABI().Methods["execute"].ID)
	args := encoded[4:]
	for i, offset := range offsets {
		putSize(args[i*abiWord:], offset)
		if i == 2 {
			putSize(args[offset:], len(inputs))
			for j, value := range inputs {
				// A sparse input's unassigned words are already zero.
				if value != nil {
					start := offset + (1+j)*abiWord
					value.FillBytes(args[start : start+abiWord])
				}
			}
		} else {
			putBytesArray(args[offset:], arrays[i])
		}
	}
	return encoded, nil
}

type managedPayload struct {
	leaf *Leaf
	data []byte
}

// abi.encode((address,uint96,bytes,bytes,bytes32[])[]) for the runtime slot.
// Permission lookup already established a zero native value and equal data/mask
// lengths. The output owns all copied bytes, including caller replacements.
func packManaged(actions []managedPayload) ([]byte, error) {
	if len(actions) > (math.MaxInt-2*abiWord)/abiWord {
		return nil, errors.New("managed action array exceeds addressable memory")
	}
	total := 2*abiWord + len(actions)*abiWord
	for _, action := range actions {
		// Five tuple words and the three lengths of its dynamic fields.
		if !addSize(&total, 8*abiWord+paddedBytes(len(action.data))) ||
			!addSize(&total, paddedBytes(len(action.leaf.DataMask))) ||
			!addSize(&total, uint64(len(action.leaf.Proof))*abiWord) {
			return nil, errors.New("managed actions exceed addressable memory")
		}
	}
	encoded := make([]byte, total)
	putSize(encoded, abiWord)
	putSize(encoded[abiWord:], len(actions))
	elements := encoded[2*abiWord:]
	tail := len(actions) * abiWord
	for i, action := range actions {
		putSize(elements[i*abiWord:], tail)
		tuple := elements[tail:]
		copy(tuple[12:32], action.leaf.Target[:])
		next := 5 * abiWord
		putSize(tuple[2*abiWord:], next)
		next += putBytes(tuple[next:], action.data)
		putSize(tuple[3*abiWord:], next)
		next += putBytes(tuple[next:], action.leaf.DataMask)
		putSize(tuple[4*abiWord:], next)
		putSize(tuple[next:], len(action.leaf.Proof))
		next += abiWord
		for _, hash := range action.leaf.Proof {
			copy(tuple[next:], hash[:])
			next += abiWord
		}
		tail += next
	}
	return encoded, nil
}
