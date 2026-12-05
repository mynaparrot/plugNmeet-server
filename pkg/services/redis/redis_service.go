package redisservice

import (
	"context"
	"time"

	"github.com/mynaparrot/plugnmeet-insights/mcp"
	insightsstore "github.com/mynaparrot/plugnmeet-insights/store"
	"github.com/mynaparrot/plugnmeet-server/pkg/config"
	"github.com/redis/go-redis/v9"
	"github.com/sirupsen/logrus"
	"go.uber.org/fx"
)

const (
	Prefix          = insightsstore.Prefix
	TotalUsageField = insightsstore.TotalUsageField
)

// RedisService is the room/session state store of b-server. The insights
// counters and AI agent state live in the embedded insights store.
type RedisService struct {
	*insightsstore.Store
	ctx              context.Context
	rc               redis.UniversalClient
	defaultTTL       time.Duration
	unlockScriptExec *redis.Script
	renewScriptExec  *redis.Script
	logger           *logrus.Entry
}

var (
	_ mcp.CacheStore     = (*RedisService)(nil)
	_ mcp.QuizStore      = (*RedisService)(nil)
	_ mcp.QuizDraftStore = (*RedisService)(nil)
	_ mcp.ProgressStore  = (*RedisService)(nil)
)

type Args struct {
	fx.In
	Ctx    context.Context
	Rc     redis.UniversalClient
	App    *config.AppConfig
	Logger *logrus.Logger
}

func New(args Args) *RedisService {
	logger := args.Logger.WithField("service", "redis")
	return &RedisService{
		Store:            insightsstore.New(insightsstore.Args{Ctx: args.Ctx, Rc: args.Rc, DefaultTTL: *args.App.RedisInfo.DefaultTTL, Logger: logger}),
		ctx:              args.Ctx,
		rc:               args.Rc,
		defaultTTL:       *args.App.RedisInfo.DefaultTTL,
		unlockScriptExec: redis.NewScript(unlockScript),
		renewScriptExec:  redis.NewScript(renewScript),
		logger:           logger,
	}
}

func (s *RedisService) DeleteKeys(allKeys []string) error {
	_, err := s.rc.Del(s.ctx, allKeys...).Result()
	if err != nil {
		return err
	}
	return nil
}

func (s *RedisService) ScanKeys(pattern string) ([]string, error) {
	var cursor uint64
	var allKeys []string

	for {
		keys, nextCursor, err := s.rc.Scan(s.ctx, cursor, pattern, 0).Result()
		if err != nil {
			return nil, err
		}
		allKeys = append(allKeys, keys...)
		if nextCursor == 0 {
			break
		}
		cursor = nextCursor
	}
	return allKeys, nil
}

// resolveTTL returns the TTL a write should use: the caller's value when it is
// positive, otherwise the configured default. It keeps every key of the service
// expiring, as a zero TTL would make the key permanent.
func (s *RedisService) resolveTTL(ttl time.Duration) time.Duration {
	if ttl <= 0 {
		return s.defaultTTL
	}
	return ttl
}
