//go:build !darwin && !linux

package runner

func holder(int) string { return "" }
