package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"

	"github.com/Radon10043/kia/pkg/cli"
	_ "github.com/Radon10043/kia/pkg/os/asterinas"
	_ "github.com/Radon10043/kia/pkg/os/blueos"
	_ "github.com/Radon10043/kia/pkg/os/freebsd"
	_ "github.com/Radon10043/kia/pkg/os/fuchsia"
	_ "github.com/Radon10043/kia/pkg/os/linux"
	_ "github.com/Radon10043/kia/pkg/os/netbsd"
	_ "github.com/Radon10043/kia/pkg/os/openbsd"
	_ "github.com/Radon10043/kia/pkg/os/ruxos"
	"github.com/Radon10043/kia/pkg/proc"
)

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if err := cli.Execute(ctx, os.Args[1:], os.Stdout, os.Stderr); err != nil {
		cli.PrintError(os.Stderr, err)
		os.Exit(proc.ExitCode(err))
	}
}
