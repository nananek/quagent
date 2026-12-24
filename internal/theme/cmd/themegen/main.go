package main

import (
	"flag"
	"fmt"
	"os"

	"github.com/nananek/quagent/internal/theme"
)

func main() {
	out := flag.String("out", ".", "出力先ディレクトリ")
	flag.Parse()
	if err := theme.WriteAssets(*out); err != nil {
		fmt.Fprintf(os.Stderr, "theme: %v\n", err)
		os.Exit(1)
	}
}
