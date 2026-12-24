//go:generate go run ../.. -root . -out ./internal/di -pkg di

package main

import (
	"log"
	"os"

	"github.com/J3olchara/ddi/examples/hello/internal/di"
)

func main() {
	application := di.Initialize(os.Stdout)
	if err := application.Greet("Go"); err != nil {
		log.Fatal(err)
	}
}
