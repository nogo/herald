package main

import (
	"context"
	"fmt"
	"os"

	"github.com/nogo/herald/cmd"
	"github.com/nogo/herald/install"
	"github.com/nogo/herald/internal/server"
)

func main() {
	args := os.Args[1:]
	ctx := context.Background()
	if len(args) > 0 {
		switch args[0] {
		case "install", "upgrade":
			if err := install.Run(ctx, args[0], args[1:]); err != nil {
				fmt.Fprintln(os.Stderr, err)
				os.Exit(1)
			}
			return
		case "helper", "secret", "exec-creds", "version":
			if cmd.Execute(ctx, args) != nil {
				os.Exit(1)
			}
			return
		}
	}
	if err := server.Run(ctx, args); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
