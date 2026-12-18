//go:build !windows

package main

func expandPackPath(path string) string { return path }
