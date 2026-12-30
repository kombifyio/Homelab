//go:build !linux

package main

import (
	"context"
	"errors"
)

func runCleanStart(context.Context, []string) error {
	return errors.New("a clean start replaces a running Linux and is only available there")
}
