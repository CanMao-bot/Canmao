package autonote

import "sync"

// memoryWatermarks 是进程内水位，用于测试与“持久化存储不可用”的降级路径。
type memoryWatermarks struct {
	mu   sync.Mutex
	data map[string]watermark
}

type watermark struct {
	seq    int
	digest string
}

func newMemoryWatermarks() *memoryWatermarks {
	return &memoryWatermarks{data: map[string]watermark{}}
}

func (w *memoryWatermarks) Get(key string) (int, string, bool) {
	w.mu.Lock()
	defer w.mu.Unlock()
	v, ok := w.data[key]
	return v.seq, v.digest, ok
}

func (w *memoryWatermarks) Put(key string, seq int, digest string) error {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.data[key] = watermark{seq: seq, digest: digest}
	return nil
}
