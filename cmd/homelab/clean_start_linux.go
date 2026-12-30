package main

import (
	"context"
	"errors"
	"flag"
	"os"

	"github.com/kombifyio/homelab/internal/cleanstart"
)

// runCleanStart implements `homelab clean-start`. install.sh --clean-start runs
// `run`; `switch` and `memory` are the later stages of the same replacement and
// are never typed by a person.
func runCleanStart(ctx context.Context, args []string) error {
	if len(args) == 0 {
		return errors.New("usage: homelab clean-start run --server <url> --token-file <file>")
	}
	switch args[0] {
	case "run":
		opts := cleanstart.Options{Out: os.Stdout}
		flags := flag.NewFlagSet("homelab clean-start run", flag.ContinueOnError)
		flags.StringVar(&opts.Server, "server", "", "control-plane base URL of the connect command")
		flags.StringVar(&opts.TokenFile, "token-file", "", "file holding the one-time pairing capability")
		flags.StringVar(&opts.LANPin, "lan-pin", "", "key pin (sha256//...) of a private LAN bridge")
		flags.StringVar(&opts.EraseDisk, "erase-disk", "", "confirm the erase of this disk without a prompt")
		flags.StringVar(&opts.Release, "release", "", "kit release whose image is installed (default: the newest with an image)")
		if err := flags.Parse(args[1:]); err != nil {
			return err
		}
		return cleanstart.Run(ctx, opts)
	case "switch":
		if os.Geteuid() != 0 || os.Getenv("INVOCATION_ID") == "" {
			return errors.New("clean-start switch runs only as the unit that clean-start run starts")
		}
		return cleanstart.Switch(ctx)
	case "memory":
		if os.Getpid() != 1 {
			return errors.New("clean-start memory runs only as the first process of the memory system")
		}
		cleanstart.Memory(ctx)
	}
	return errors.New("unknown clean-start stage")
}
