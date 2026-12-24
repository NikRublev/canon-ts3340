//go:build !darwin

package main

func runWindow(string, string, func(), func()) bool { return false }
