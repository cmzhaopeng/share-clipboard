//go:build !linux && !darwin

package app

func diskFree(string) (int64, bool) {
	return 0, false
}
