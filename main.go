package main

import (
	"flag"
	"fmt"
	"os"
	"time"
)

func main() {
	root := flag.String("root", ".", "microservice root dir (load ./... from here)")
	out := flag.String("out", "./internal/di", "output directory for generated di package")
	pkg := flag.String("pkg", "di", "generated package name")
	// На холодном кеше self-hosted раннера packages.Load всего сервиса занимает минуты —
	// 90 с по умолчанию роняли `go generate` в CI (context deadline exceeded).
	timeout := flag.Duration("timeout", 5*time.Minute, "packages.Load timeout (safety net for hanging loads)")
	flag.Parse()

	if err := Generate(Options{
		RootDir:     *root,
		OutDir:      *out,
		OutPkgName:  *pkg,
		OutFileName: "providers_gen.go",
		LoadTimeout: *timeout,
	}); err != nil {
		fmt.Fprintln(os.Stderr, "ddi error:", err)
		os.Exit(1)
	}
}
