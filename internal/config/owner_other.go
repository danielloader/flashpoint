//go:build !unix

package config

import "io/fs"

// canCheckOwner is false where file ownership isn't implemented; FindRoot
// then fails closed and uses only a config in the starting directory.
const canCheckOwner = false

func ownedByMe(fs.FileInfo) bool { return false }
