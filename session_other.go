//go:build !windows

package main

func prepareSession() func() {
	return func() {}
}
