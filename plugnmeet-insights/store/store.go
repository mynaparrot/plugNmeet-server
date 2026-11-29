package store

import (
	"context"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
)

const (
	Prefix          = "pnm:"
	TotalUsageField = "total_usage"
)

// Store keeps the insights state and usage counters in Redis. It owns no
// lifecycle: the caller passes a connected client.
type Store struct {
	ctx        context.Context
	rc         redis.UniversalClient
	defaultTTL time.Duration
	logger     *logrus.Entry
}

type Args struct {
	Ctx        context.Context
	Rc         redis.UniversalClient
	DefaultTTL time.Duration
	Logger     *logrus.Entry
}

func New(args Args) *Store {
	logger := args.Logger
	if logger == nil {
		logger = logrus.New().WithField("service", "redis")
	}
	return &Store{
		ctx:        args.Ctx,
		rc:         args.Rc,
		defaultTTL: args.DefaultTTL,
		logger:     logger,
	}
}

func (s *Store) GetRedisClient() redis.UniversalClient {
	return s.rc
}

func (s *Store) resolveTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return s.defaultTTL
	}
	return ttl
}
