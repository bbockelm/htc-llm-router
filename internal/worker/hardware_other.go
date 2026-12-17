//go:build !darwin

package worker

func platformHardware() string { return "" }
