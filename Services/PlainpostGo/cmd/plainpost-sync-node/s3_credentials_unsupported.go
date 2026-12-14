//go:build !darwin && !linux

package main

func readMountedS3Credential(string) ([]byte, error) { return nil, errMountedS3Credential }

func wipeNodeCredential([]byte) {}
