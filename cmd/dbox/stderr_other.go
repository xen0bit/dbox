//go:build !linux

package main

import "errors"

func redirectStderr(string) (func(), error) { return nil, errors.New("not supported") }
