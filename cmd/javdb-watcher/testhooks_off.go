//go:build !testhooks

package main

// applyTestHooks is a no-op in the production build. Tests build the binary
// with -tags testhooks to opt into test-only env overrides.
func applyTestHooks(_ func(string) (string, bool), _ *runtimeOverrides) {}
