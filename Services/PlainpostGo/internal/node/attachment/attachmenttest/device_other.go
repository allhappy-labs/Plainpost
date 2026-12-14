//go:build !unix

package attachmenttest

func device(string) (uint64, bool) { return 0, true }
