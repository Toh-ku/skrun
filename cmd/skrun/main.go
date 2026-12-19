package main

import (
	"fmt"
	"os"
)

const version = "0.1.0-dev"

func main() {
	if len(os.Args) < 2 {
		printUsage()
		os.Exit(0)
	}

	switch os.Args[1] {
	case "version", "-v", "--version":
		fmt.Printf("skrun %s\n", version)
	case "doctor":
		fmt.Println("skrun doctor: container engine & client environment diagnostics (TODO)")
	case "install":
		fmt.Println("skrun install: pull OCI image, verify permissions, sync SKILL.md (TODO)")
	case "run":
		fmt.Println("skrun run: invoke a containerized skill tool via CLI (TODO)")
	case "serve":
		fmt.Println("skrun serve: start unified MCP gateway (TODO)")
	case "audit":
		fmt.Println("skrun audit: inspect local invocation audit logs (TODO)")
	case "remove":
		fmt.Println("skrun remove: cleanly uninstall a skill and its synced files (TODO)")
	case "help", "-h", "--help":
		printUsage()
	default:
		fmt.Fprintf(os.Stderr, "unknown command: %s\n\n", os.Args[1])
		printUsage()
		os.Exit(1)
	}
}

func printUsage() {
	fmt.Print(`skrun — Containerized Agent Skill Runtime & Unified MCP Gateway

Usage:
  skrun <command> [arguments]

Commands:
  doctor     Check local container engine (Docker/Podman/OrbStack) and AI client setup
  install    Install a skill, review permissions, and sync SKILL.md
  run        Execute a skill tool directly from the terminal
  serve      Start the unified MCP gateway (stdio / Streamable HTTP)
  audit      View local skill invocation audit logs
  remove     Uninstall a skill and clean up synced workflows
  version    Print version information
`)
}
