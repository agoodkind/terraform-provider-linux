// Package main serves the terraform-provider-linux plugin over the
// Terraform plugin protocol.
package main

import (
	"context"
	"flag"
	"log/slog"
	"os"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"

	"github.com/agoodkind/terraform-provider-linux/internal/provider"
)

// version is set by goreleaser.
var version = "dev"

func main() {
	var debug bool
	flag.BoolVar(&debug, "debug", false, "run the provider with support for debuggers like delve")
	flag.Parse()

	err := providerserver.Serve(
		context.Background(),
		provider.New(version),
		providerserver.ServeOpts{
			Address: "registry.tf.infra.goodkind.io/goodkind/linux",
			Debug:   debug,
		},
	)
	if err != nil {
		slog.Error("provider server failed", "version", version, "err", err)
		os.Exit(1)
	}
}
