package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"github.com/orka-agents/orka/contrib/workflow/internal/runner"
)

func main() {
	once := flag.Bool("once", false, "advance once without waiting for tasks or timers")
	flag.Usage = func() { fmt.Fprintln(os.Stderr, runner.Usage); flag.PrintDefaults() }
	flag.Parse()
	a := runner.Client{
		Server: os.Getenv("ORKA_SERVER"), Namespace: os.Getenv("ORKA_NAMESPACE"), Token: os.Getenv("ORKA_TOKEN")}
	if err := runner.Execute(context.Background(), a, flag.Args(), *once); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}
