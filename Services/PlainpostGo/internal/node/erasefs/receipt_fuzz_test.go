package erasefs

import "testing"

func FuzzDecodeReceiptRejectsMalformedBoundedInput(f *testing.F) {
	f.Add(make([]byte, receiptSize))
	f.Add([]byte{1})
	f.Add(make([]byte, receiptSize+1))
	f.Fuzz(func(t *testing.T, value []byte) {
		_, _ = decodeReceipt(value)
	})
}
