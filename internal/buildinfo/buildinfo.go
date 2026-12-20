// Package buildinfo holds values injected at link time.
package buildinfo

// Version is set with -ldflags "-X github.com/CapSOSkw/ghc-proxy-go/internal/buildinfo.Version=v0.1.0".
var Version = "dev"

// Commit is set with -ldflags "-X github.com/CapSOSkw/ghc-proxy-go/internal/buildinfo.Commit=<sha>".
var Commit = "unknown"
