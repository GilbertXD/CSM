//go:build unix

package auth

import "os"

func publishAuth(src, dst string) error { return os.Link(src, dst) }
