package main

import (
	"fmt"
	"net/http"

	"example.com/calc/mathx"
)

func main() {
	http.HandleFunc("/add", func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintln(w, mathx.Add(1, 2))
	})
	http.ListenAndServe(":8080", nil)
}
