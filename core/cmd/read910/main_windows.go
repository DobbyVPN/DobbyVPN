package main

import (
	"core/routing"
	"fmt"
	w "golang.zx2c4.com/wireguard/windows/tunnel/winipcfg"
	"os"
	"strconv"
)

func main() {
	if len(os.Args) != 3 {
		os.Exit(2)
	}
	index, e := strconv.ParseUint(os.Args[1], 10, 32)
	if e != nil {
		os.Exit(2)
	}
	expected, e := strconv.ParseUint(os.Args[2], 10, 64)
	if e != nil {
		os.Exit(2)
	}
	id, e := w.LUIDFromIndex(uint32(index))
	if e != nil || uint64(id) != expected {
		os.Exit(2)
	}
	groups := routing.Group910(id)
	state := routing.Read910(id)
	again, e := w.LUIDFromIndex(uint32(index))
	if e != nil || again != id {
		os.Exit(2)
	}
	fmt.Println(groups, state)
}
