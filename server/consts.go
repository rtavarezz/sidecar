package server

import "time"

const (
	SeqBlockTime = 2 * time.Second
	// it is allowed to register & exit a rollup 2 epochs behind
	// but usually that is too marginal and prune to fail
	EpochAmortization = 5
)
