package main

import (
	"testing"

	"github.com/bongo-project/bongo/internal/clitest"
)

func TestStableFlagsStay(t *testing.T) { clitest.StableFlags(t, rootCmd) }
