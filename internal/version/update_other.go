//go:build !linux && !darwin

package version

import "os"

func openUpdateFile(*os.Root, string) (*os.File, error) { return nil, os.ErrInvalid }
func privateCacheFile(os.FileInfo) bool                 { return false }
func lockUpdateDir(*os.Root) (*os.File, error)          { return nil, os.ErrInvalid }
