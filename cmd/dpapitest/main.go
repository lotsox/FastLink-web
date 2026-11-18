package main

import (
	"fmt"
	"os"

	"flappweb/internal/clientimport"
)

func main() {
	b, err := os.ReadFile(os.Args[1])
	if err != nil {
		panic(err)
	}
	out, err := clientimport.DPAPIUnprotect(b)
	if err != nil {
		panic(err)
	}
	fmt.Println("len:", len(out))
	n := 32
	if len(out) < n {
		n = len(out)
	}
	fmt.Printf("head hex: %x\n", out[:n])
	fmt.Printf("head str: %q\n", string(out[:n]))
}
