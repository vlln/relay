package main

import (
	"context"
	"flag"
	"fmt"
	"os"

	"relay-provider-gateway/internal/config"
	"relay-provider-gateway/internal/gateway"
)

func main() {
	os.Exit(run())
}

func run() int {
	serve := flag.NewFlagSet("serve", flag.ExitOnError)
	stdio := serve.Bool("stdio", false, "serve the gateway protocol over stdin/stdout")
	configPath := serve.String("config", "", "gateway config path")
	validate := flag.NewFlagSet("validate-config", flag.ExitOnError)
	validateConfigPath := validate.String("config", "", "gateway config path")

	if len(os.Args) < 2 {
		fmt.Fprintln(os.Stderr, "usage: relay-provider-gateway <serve|validate-config> [options]")
		return 2
	}

	switch os.Args[1] {
	case "serve":
		if err := serve.Parse(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "parse flags: %v\n", err)
			return 2
		}
		if !*stdio {
			fmt.Fprintln(os.Stderr, "serve currently requires --stdio")
			return 2
		}
		cfg, err := config.Load(*configPath)
		if err != nil {
			fmt.Fprintf(os.Stderr, "load config: %v\n", err)
			return 1
		}
		if err := gateway.ServeStdio(context.Background(), os.Stdin, os.Stdout, cfg); err != nil {
			fmt.Fprintf(os.Stderr, "serve stdio: %v\n", err)
			return 1
		}
		return 0
	case "validate-config":
		if err := validate.Parse(os.Args[2:]); err != nil {
			fmt.Fprintf(os.Stderr, "parse flags: %v\n", err)
			return 2
		}
		if _, err := config.Load(*validateConfigPath); err != nil {
			fmt.Fprintf(os.Stderr, "validate config: %v\n", err)
			return 1
		}
		fmt.Fprintln(os.Stdout, "ok")
		return 0
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n", os.Args[1])
		return 2
	}
}
