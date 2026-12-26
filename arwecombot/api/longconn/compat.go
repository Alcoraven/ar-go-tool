package longconn

// Go 1.20 lacks the built-in min used to size upload chunks.
func min(a, b int64) int64 {
	if a < b {
		return a
	}
	return b
}
