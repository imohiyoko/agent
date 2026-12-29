//go:build !darwin

package server

import (
	"errors"
	"net"
)

// peerUID is only needed where the proxies listen on TCP (macOS).
func peerUID(_, _ *net.TCPAddr) (int, error) {
	return 0, errors.New("not supported on this system")
}
