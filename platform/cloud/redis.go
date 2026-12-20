package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/redis/go-redis/v9"
)

// RedisCluster is the only supported coordination backend. It always uses
// go-redis ClusterClient; standalone mode is intentionally not implemented.
type RedisCluster struct {
	client *redis.ClusterClient
}

// NewRedisCluster connects to a Redis Cluster and refuses to start unless the
// cluster reports cluster_state:ok with at least three known nodes.
func NewRedisCluster(ctx context.Context, addrs []string, username, password string) (*RedisCluster, error) {
	if len(addrs) == 0 {
		return nil, errors.New("redis cluster addresses are required")
	}
	client := redis.NewClusterClient(&redis.ClusterOptions{
		Addrs:        addrs,
		Username:     username,
		Password:     password,
		PoolSize:     32,
		MinIdleConns: 2,
		ReadOnly:     false,
		DialTimeout:  5 * time.Second,
		ReadTimeout:  10 * time.Second,
		WriteTimeout: 5 * time.Second,
		MaxRedirects: 8,
	})
	rc := &RedisCluster{client: client}
	if err := rc.verify(ctx); err != nil {
		_ = client.Close()
		return nil, err
	}
	return rc, nil
}

func (r *RedisCluster) verify(ctx context.Context) error {
	if err := r.client.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("redis cluster ping: %w", err)
	}
	info, err := r.client.ClusterInfo(ctx).Result()
	if err != nil {
		return fmt.Errorf("redis CLUSTER INFO failed (only Redis Cluster mode is supported): %w", err)
	}
	fields := parseInfoFields(info)
	if fields["cluster_state"] != "ok" {
		return fmt.Errorf("redis cluster state is %q, expected ok", fields["cluster_state"])
	}
	known, _ := strconv.Atoi(fields["cluster_known_nodes"])
	if known < 3 {
		return fmt.Errorf("redis cluster reports %d known nodes; at least 3 cluster nodes are required", known)
	}
	return nil
}

func parseInfoFields(info string) map[string]string {
	out := make(map[string]string)
	for _, line := range strings.Split(info, "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		if k, v, ok := strings.Cut(line, ":"); ok {
			out[k] = v
		}
	}
	return out
}

// Health verifies the cluster connection.
func (r *RedisCluster) Health(ctx context.Context) error {
	if r == nil || r.client == nil {
		return errors.New("redis cluster not configured")
	}
	return r.client.Ping(ctx).Err()
}

// Close closes the cluster client.
func (r *RedisCluster) Close() error {
	if r == nil || r.client == nil {
		return nil
	}
	return r.client.Close()
}

// SessionLockKey keeps all keys for one session in the same hash slot.
func SessionLockKey(sessionID string) string {
	return "mote:cloud:lock:session:{" + sessionID + "}"
}

// SessionRouteKey caches the current sandbox binding for a session.
func SessionRouteKey(sessionID string) string {
	return "mote:cloud:route:session:{" + sessionID + "}"
}

// Route is the cached session-to-sandbox binding.
type Route struct {
	SandboxID  string `json:"sandbox_id"`
	URL        string `json:"url"`
	ConfigHash string `json:"config_hash"`
}

var releaseLockScript = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
  return redis.call("del", KEYS[1])
end
return 0
`)

var renewLockScript = redis.NewScript(`
if redis.call("get", KEYS[1]) == ARGV[1] then
  return redis.call("pexpire", KEYS[1], ARGV[2])
end
return 0
`)

// Lock is a Redis Cluster distributed lock with automatic renewal.
type Lock struct {
	redis   *RedisCluster
	key     string
	token   string
	ttl     time.Duration
	stop    chan struct{}
	done    chan struct{}
	mu      sync.Mutex
	release sync.Once
}

// Lock waits for a distributed lock on key. wait bounds how long to wait for
// another holder; ttl bounds an unrenewed lease.
func (r *RedisCluster) Lock(ctx context.Context, key string, ttl, wait time.Duration) (*Lock, error) {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	if wait <= 0 {
		wait = 10 * time.Second
	}
	token := randomHex(16)
	deadline := time.Now().Add(wait)
	for {
		ok, err := r.client.SetNX(ctx, key, token, ttl).Result()
		if err != nil {
			return nil, fmt.Errorf("acquire lock %s: %w", key, err)
		}
		if ok {
			break
		}
		if time.Now().After(deadline) {
			return nil, fmt.Errorf("timeout waiting for lock %s", key)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(40 * time.Millisecond):
		}
	}
	l := &Lock{redis: r, key: key, token: token, ttl: ttl, stop: make(chan struct{}), done: make(chan struct{})}
	go l.renewLoop()
	return l, nil
}

func (l *Lock) renewLoop() {
	defer close(l.done)
	interval := l.ttl / 3
	if interval < time.Second {
		interval = time.Second
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-l.stop:
			return
		case <-ticker.C:
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			_, _ = renewLockScript.Run(ctx, l.redis.client, []string{l.key}, l.token, l.ttl.Milliseconds()).Result()
			cancel()
		}
	}
}

// Release frees the lock only when this holder still owns it.
func (l *Lock) Release() {
	if l == nil {
		return
	}
	l.release.Do(func() {
		close(l.stop)
		<-l.done
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = releaseLockScript.Run(ctx, l.redis.client, []string{l.key}, l.token).Result()
	})
}

// TryLock attempts to acquire a lock without waiting.
func (r *RedisCluster) TryLock(ctx context.Context, key string, ttl time.Duration) (*Lock, error) {
	if ttl <= 0 {
		ttl = 60 * time.Second
	}
	token := randomHex(16)
	ok, err := r.client.SetNX(ctx, key, token, ttl).Result()
	if err != nil {
		return nil, err
	}
	if !ok {
		return nil, nil
	}
	l := &Lock{redis: r, key: key, token: token, ttl: ttl, stop: make(chan struct{}), done: make(chan struct{})}
	go l.renewLoop()
	return l, nil
}

// CacheRoute stores a session binding in Redis Cluster.
func (r *RedisCluster) CacheRoute(ctx context.Context, sessionID string, route Route, ttl time.Duration) error {
	if r == nil || r.client == nil {
		return nil
	}
	data, err := json.Marshal(route)
	if err != nil {
		return err
	}
	if ttl <= 0 {
		ttl = 15 * time.Minute
	}
	return r.client.Set(ctx, SessionRouteKey(sessionID), data, ttl).Err()
}

// GetRoute returns a cached session binding, or nil when absent.
func (r *RedisCluster) GetRoute(ctx context.Context, sessionID string) (*Route, error) {
	if r == nil || r.client == nil {
		return nil, nil
	}
	data, err := r.client.Get(ctx, SessionRouteKey(sessionID)).Bytes()
	if errors.Is(err, redis.Nil) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var route Route
	if err := json.Unmarshal(data, &route); err != nil {
		return nil, nil
	}
	return &route, nil
}

// DeleteRoute drops a cached binding.
func (r *RedisCluster) DeleteRoute(ctx context.Context, sessionID string) error {
	if r == nil || r.client == nil {
		return nil
	}
	return r.client.Del(ctx, SessionRouteKey(sessionID)).Err()
}
