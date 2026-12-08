//go:build !linux && !windows

package worker

import (
	"errors"
	"time"
)

func osIdle(cfg *Config) (time.Duration, string, error) {
	return 0, "", errors.New("no idle detection on this OS (set force_idle = yes to test)")
}

func processNames() (map[string]bool, error) { return nil, errors.New("unsupported") }
