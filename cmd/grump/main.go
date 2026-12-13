package main

import (
	"errors"
	"fmt"
	"os"
)

const usage = "grump serve POLICY | grump reserve KEY CHALLENGE_FILE [CHOICE] | grump get ID | grump sign ID | grump reconcile ID [TX] | grump audit [AFTER] | grump exposure SCOPE | grump pause | grump resume"

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) == 0 {
		return errors.New(usage)
	}
	switch args[0] {
	case "help", "--help", "-h":
		fmt.Println("grump\nAutonomous agents. Accountable spending.\n" + usage)
		return nil
	case "serve":
		if len(args) != 2 {
			return errors.New(usage)
		}
		return serve(args[1])
	default:
		return command(args)
	}
}
