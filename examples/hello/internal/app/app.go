package app

import (
	"fmt"
	"io"
)

type Greeter struct {
	greeting string
}

//di:new
//di:name(friendly)
func NewFriendlyGreeter() *Greeter {
	return &Greeter{greeting: "Hello"}
}

//di:new
//di:name(formal)
func NewFormalGreeter() *Greeter {
	return &Greeter{greeting: "Good day"}
}

type App struct {
	output  io.Writer
	greeter *Greeter
}

//di:main
//di:name(app)
func NewApp(
	output io.Writer,
	//di:by_name(friendly)
	greeter *Greeter,
) *App {
	return &App{output: output, greeter: greeter}
}

func (app *App) Greet(name string) error {
	_, err := fmt.Fprintf(app.output, "%s, %s!\n", app.greeter.greeting, name)
	return err
}
