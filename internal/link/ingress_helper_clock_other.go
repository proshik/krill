//go:build !linux

package link

import (
	"errors"
	"time"
)

func ingressBootElapsed() (time.Duration, error) {
	return 0, errors.New("ingress helper requires a Linux boot clock")
}
