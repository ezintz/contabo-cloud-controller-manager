// Command inside is what the end-to-end test runs in its cluster: a storage
// driver whose volumes can move between nodes, and a program that writes to such
// a volume.
package main

import (
	"log"
	"os"
)

func main() {
	if len(os.Args) == 2 {
		switch os.Args[1] {
		case "driver":
			log.Fatal(serveDriver())
		case "writer":
			log.Fatal(write())
		}
	}
	log.Fatal("usage: inside driver|writer")
}
