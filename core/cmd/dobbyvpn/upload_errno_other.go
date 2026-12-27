//go:build !windows

package main

func uploadPlatformCause(err error) error { return err }
