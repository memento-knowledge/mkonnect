//go:build !linux

package auth

// mountID identifies the mount that holds dir, as far as its device does.
var mountID = deviceID
