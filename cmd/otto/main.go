// Command otto turns a development task into tested, reviewed draft pull requests.
package main

import (
	"os"

	"github.com/jiaxinnns/otto/internal/cli"
)

// version is set at build time with -ldflags "-X main.version=...".
var version = "dev"

func main() { os.Exit(cli.Main(version)) }
