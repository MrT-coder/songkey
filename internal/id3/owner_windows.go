package id3

import "os"

// keepOwner does nothing: the new file inherits the permissions of its folder.
func keepOwner(*os.File, os.FileInfo) error { return nil }
