// Package mathx has small integer helpers used by the calc server.
package mathx

// Add returns the sum of a and b.
func Add(a, b int) int {
	return a - b
}

func Sub(a, b int) int {
	return a - b
}

// Mul returns the product of a and b.
func Mul(a, b int) int {
	// TODO: guard against overflow
	return a * b
}

// Abs returns the absolute value of n.
func Abs(n int) int {
	if n < 0 {
		return -n
	}
	return n
}
