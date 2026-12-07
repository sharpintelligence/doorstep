package main

import (
	"context"
	"fmt"
	"os"
	"os/signal"
	"syscall"
	_ "time/tzdata"

	"github.com/sharpintelligence/doorstep/internal/cli"
)

func main() {
	if v, _ := os.LookupEnv("DOORSTEP_STAGED"); v == "true" {
		fmt.Fprintln(os.Stderr, "doorstep: deliberate staging failure for the broken-candidate test (doorstep-ehl.8.5); reverted by the next commit")
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	context.AfterFunc(ctx, stop)
	code := cli.Run(ctx, os.Args[1:], os.Stdout, os.Stderr, os.LookupEnv)
	stop()
	os.Exit(code)
}
