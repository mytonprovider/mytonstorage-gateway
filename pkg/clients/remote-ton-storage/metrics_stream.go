package remotetonstorage

import (
	"errors"
	"io"
	"sync"
	"time"
)

// meteredStream wraps the file stream to record bytes, ttfb, duration and active stream gauge.
type meteredStream struct {
	io.ReadCloser
	start         time.Time
	metrics       *RemoteTONStorageMetrics
	firstByteOnce *sync.Once
	ttfbObserved  bool
	closed        sync.Once
	onClose       func()
	size          uint64
	read          uint64
	readErr       error
}

func (m *meteredStream) Read(p []byte) (int, error) {
	n, err := m.ReadCloser.Read(p)
	if n > 0 && m.metrics != nil {
		m.firstByteOnce.Do(func() {
			m.metrics.streamFileTTFB.WithLabelValues("success").Observe(time.Since(m.start).Seconds())
			m.ttfbObserved = true
		})
		m.metrics.streamFileBytes.Add(float64(n))
	}
	m.read += uint64(n)
	if err != nil && !errors.Is(err, io.EOF) {
		m.readErr = err
	}
	return n, err
}

func (m *meteredStream) Close() error {
	var errRet error
	m.closed.Do(func() {
		if m.onClose != nil {
			m.onClose()
		}
		errRet = m.ReadCloser.Close()
		if m.metrics != nil {
			m.metrics.streamFileDuration.WithLabelValues(m.result()).Observe(time.Since(m.start).Seconds())
			m.metrics.activeStreams.Dec()
		}
	})
	return errRet
}

// result is "success" for a stream read to its size, "error" for a failed read and "closed" when the reader left first.
func (m *meteredStream) result() string {
	switch {
	case m.read == m.size:
		return "success"
	case m.readErr != nil:
		return "error"
	default:
		return "closed"
	}
}
