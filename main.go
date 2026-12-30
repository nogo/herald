package main

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"

	"github.com/nogo/herald/cmd"
	"github.com/nogo/herald/install"
	"github.com/nogo/herald/internal/server"
)

func main() {
	err := run(context.Background(), os.Args[1:])
	if err == nil {
		return
	}
	if shown := new(server.Shown); !errors.As(err, shown) {
		fmt.Fprintln(os.Stderr, "herald:", err)
	}
	os.Exit(1)
}

func run(ctx context.Context, args []string) error {
	if len(args) > 0 {
		switch args[0] {
		case "install", "upgrade":
			err := install.Run(ctx, args[0], args[1:])
			if exit := new(exec.ExitError); errors.As(err, &exit) {
				return server.Shown{Err: err} // the script has said why
			}
			return err
		case "--version":
			return cmd.Execute(ctx, []string{"version"})
		case "helper", "secret", "exec-creds", "version":
			return cmd.Execute(ctx, args)
		}
	}
	return server.Run(ctx, args)
}
