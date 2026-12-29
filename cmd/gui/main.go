package main

import (
	_ "embed"
	"log"

	"memcached-gui/internal/ui"
)

//go:embed build/appicon.png
var appIcon []byte

func main() {
	if err := ui.Run(appIcon); err != nil {
		log.Fatal(err)
	}
}
