package transport

import "time"

const processWaitDelay = 3 * time.Second

type LocalTransport struct {
	shellTransport
}

func (t *LocalTransport) Close() error { return nil }
