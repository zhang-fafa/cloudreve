package interact

import (
	"context"
	"sync"
	"time"

	"github.com/cloudreve/Cloudreve/v4/application/dependency"
	"github.com/cloudreve/Cloudreve/v4/ent"
	"github.com/cloudreve/Cloudreve/v4/pkg/logging"
)

const (
	likePersistQueueSize    = 4096
	likePersistBatchSize    = 200
	likePersistFlushPeriod  = 100 * time.Millisecond
	likePersistMaxAttempts  = 5
	likePersistFlushTimeout = 10 * time.Second
)

// likePersistQueue is an in-process equivalent of the MQ described in the
// design document. Operations are acknowledged from Redis immediately and
// written to MySQL in batches. The queue is bounded and blocks the producer
// when full, which prevents unbounded memory growth.
type likePersistQueue struct {
	ch     chan likeEvent
	client *ent.Client
	logger logging.Logger
}

var (
	likeQueueOnce sync.Once
	likeQueue     *likePersistQueue
)

func getLikePersistQueue(dep dependency.Dep) *likePersistQueue {
	likeQueueOnce.Do(func() {
		likeQueue = &likePersistQueue{
			ch:     make(chan likeEvent, likePersistQueueSize),
			client: dep.DBClient(),
			logger: dep.Logger().CopyWithPrefix("Like"),
		}
		go likeQueue.run()
	})

	return likeQueue
}

// enqueue returns false when the buffer is full so the caller can persist the
// event synchronously instead of losing it.
func (q *likePersistQueue) enqueue(event likeEvent) bool {
	select {
	case q.ch <- event:
		return true
	default:
		return false
	}
}

func (q *likePersistQueue) run() {
	ticker := time.NewTicker(likePersistFlushPeriod)
	defer ticker.Stop()

	batch := make([]likeEvent, 0, likePersistBatchSize)
	for {
		select {
		case event := <-q.ch:
			batch = append(batch, event)
			if len(batch) >= likePersistBatchSize {
				q.flush(batch)
				batch = make([]likeEvent, 0, likePersistBatchSize)
			}
		case <-ticker.C:
			if len(batch) == 0 {
				continue
			}
			q.flush(batch)
			batch = make([]likeEvent, 0, likePersistBatchSize)
		}
	}
}

// flush blocks until the batch is persisted or all retries are exhausted. It
// intentionally does not hand off to another goroutine: within a batch the
// order of events for the same (user, item) must be preserved, otherwise a
// retried "like" could be applied after a newer "unlike".
func (q *likePersistQueue) flush(batch []likeEvent) {
	for attempt := 1; attempt <= likePersistMaxAttempts; attempt++ {
		ctx, cancel := context.WithTimeout(context.Background(), likePersistFlushTimeout)
		err := applyLikeChangesDB(ctx, q.client, batch)
		cancel()
		if err == nil {
			return
		}

		q.logger.Error("Failed to persist like events (attempt %d/%d): %s", attempt, likePersistMaxAttempts, err)
		if attempt < likePersistMaxAttempts {
			time.Sleep(time.Duration(attempt) * time.Second)
		}
	}

	q.logger.Error("Dropped %d like events after %d attempts, reconciliation is required", len(batch), likePersistMaxAttempts)
}
