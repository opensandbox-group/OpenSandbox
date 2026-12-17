// Copyright 2026 The OpenSandbox Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package renewintent

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/alibaba/opensandbox/internal/logger"
	"github.com/redis/go-redis/v9"
	"k8s.io/apimachinery/pkg/util/wait"
)

const (
	redisOpTimeout = 5 * time.Second
	publishWorkers = 4
	publishChanCap = 8192
)

type RedisPublisherConfig struct {
	QueueKey    string
	QueueMaxLen int
	MinInterval time.Duration
	Logger      logger.Logger
}

type intentReq struct {
	namespace  string
	sandboxID  string
	port       int
	requestURI string
}

type RedisPublisher struct {
	client   *redis.Client
	cfg      RedisPublisherConfig
	lastSent sync.Map
	ch       chan intentReq
	stopped  atomic.Bool
	workers  sync.WaitGroup
}

func NewRedisPublisher(ctx context.Context, client *redis.Client, cfg RedisPublisherConfig) *RedisPublisher {
	if cfg.Logger == nil {
		cfg.Logger = logger.MustNew(logger.Config{Level: "info"})
	}
	p := &RedisPublisher{client: client, cfg: cfg, ch: make(chan intentReq, publishChanCap)}
	for range publishWorkers {
		p.workers.Add(1)
		go func() {
			defer p.workers.Done()
			for {
				select {
				case req := <-p.ch:
					p.doPublish(req.namespace, req.sandboxID, req.port, req.requestURI)
				case <-ctx.Done():
					return
				}
			}
		}()
	}

	go func() {
		<-ctx.Done()
		p.stopped.Store(true)
	}()

	if cfg.MinInterval > 0 {
		p.workers.Add(1)
		go func() {
			defer p.workers.Done()
			wait.UntilWithContext(ctx, p.runCleanupThrottle, cfg.MinInterval*2)
		}()
	}
	return p
}

// Wait blocks until background workers exit after ctx cancellation.
func (p *RedisPublisher) Wait() {
	p.workers.Wait()
}

func (p *RedisPublisher) reserveIntentSlot(namespace, sandboxID string) (bool, func()) {
	if p.cfg.MinInterval <= 0 {
		return true, nil
	}

	now := time.Now()
	key := struct{ namespace, sandboxID string }{namespace: namespace, sandboxID: sandboxID}
	for {
		prev, loaded := p.lastSent.LoadOrStore(key, now)
		if !loaded {
			return true, func() { p.lastSent.CompareAndDelete(key, now) }
		}
		if now.Sub(prev.(time.Time)) < p.cfg.MinInterval {
			return false, nil
		}
		if p.lastSent.CompareAndSwap(key, prev, now) {
			return true, func() { p.lastSent.CompareAndSwap(key, now, prev) }
		}
	}
}

func (p *RedisPublisher) PublishIntent(namespace, sandboxID string, port int, requestURI string) {
	if p.stopped.Load() {
		return
	}
	ok, rollback := p.reserveIntentSlot(namespace, sandboxID)
	if !ok {
		return
	}
	select {
	case p.ch <- intentReq{namespace: namespace, sandboxID: sandboxID, port: port, requestURI: requestURI}:
	default:
		if rollback != nil {
			rollback()
		}
	}
}

func (p *RedisPublisher) doPublish(namespace, sandboxID string, port int, requestURI string) {
	if p.client == nil {
		return
	}
	intent := NewIntent(namespace, sandboxID, port, requestURI)
	payload, err := json.Marshal(intent)
	if err != nil {
		p.cfg.Logger.With(
			logger.Field{Key: "namespace", Value: namespace},
			logger.Field{Key: "sandbox_id", Value: sandboxID},
		).Errorf("renewintent: marshal intent: %v", err)
		return
	}

	ctx, cancel := context.WithTimeout(context.Background(), redisOpTimeout)
	defer cancel()
	pipe := p.client.Pipeline()
	pipe.LPush(ctx, p.cfg.QueueKey, string(payload))
	if p.cfg.QueueMaxLen > 0 {
		pipe.LTrim(ctx, p.cfg.QueueKey, 0, int64(p.cfg.QueueMaxLen-1))
	}
	_, err = pipe.Exec(ctx)
	if err != nil {
		p.cfg.Logger.With(
			logger.Field{Key: "namespace", Value: namespace},
			logger.Field{Key: "sandbox_id", Value: sandboxID},
			logger.Field{Key: "queue_key", Value: p.cfg.QueueKey},
			logger.Field{Key: "error", Value: err},
		).Errorf("renewintent: redis publish failed")
		return
	}
	p.cfg.Logger.With(
		logger.Field{Key: "namespace", Value: namespace},
		logger.Field{Key: "sandbox_id", Value: sandboxID},
		logger.Field{Key: "queue_key", Value: p.cfg.QueueKey},
	).Debugf("renewintent: published")
}

func (p *RedisPublisher) runCleanupThrottle(_ context.Context) {
	cutoff := time.Now().Add(-p.cfg.MinInterval * 2)
	p.lastSent.Range(func(key, value any) bool {
		if value.(time.Time).Before(cutoff) {
			p.lastSent.Delete(key)
		}
		return true
	})
}
