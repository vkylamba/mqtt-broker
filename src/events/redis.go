package events

import (
	"context"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"time"

	"github.com/go-redis/redis/v8"
)

const redisPageSize = 500

type redisStore struct {
	client *redis.Client
	prefix string
}

func redisConfigured() bool {
	return os.Getenv("REDIS_URL") != "" || os.Getenv("REDIS_ADDR") != "" || os.Getenv("REDIS_HOST") != ""
}

func openRedis() (*redisStore, error) {
	options, err := redisOptions()
	if err != nil {
		return nil, err
	}
	client := redis.NewClient(options)
	ctx := context.Background()
	var pingErr error
	for attempt := 1; attempt <= 12; attempt++ {
		pingErr = client.Ping(ctx).Err()
		if pingErr == nil {
			break
		}
		time.Sleep(5 * time.Second)
	}
	if pingErr != nil {
		_ = client.Close()
		return nil, fmt.Errorf("redis: %w", pingErr)
	}
	prefix := os.Getenv("REDIS_PREFIX")
	if prefix == "" {
		prefix = "mqtt:events"
	}
	return &redisStore{client: client, prefix: prefix}, nil
}

func redisOptions() (*redis.Options, error) {
	if rawURL := os.Getenv("REDIS_URL"); rawURL != "" {
		return redis.ParseURL(rawURL)
	}
	addr := os.Getenv("REDIS_ADDR")
	if addr == "" {
		port := os.Getenv("REDIS_PORT")
		if port == "" {
			port = "6379"
		}
		addr = os.Getenv("REDIS_HOST") + ":" + port
	}
	db := 0
	if rawDB := os.Getenv("REDIS_DB"); rawDB != "" {
		parsed, err := strconv.Atoi(rawDB)
		if err != nil {
			return nil, fmt.Errorf("REDIS_DB: %w", err)
		}
		db = parsed
	}
	return &redis.Options{
		Addr:     addr,
		Password: os.Getenv("REDIS_PASSWORD"),
		DB:       db,
	}, nil
}

func (s *redisStore) Insert(event Event) error {
	ctx := context.Background()
	id, err := s.client.Incr(ctx, s.prefix+":seq").Result()
	if err != nil {
		return err
	}
	received := event.ReceivedAt
	if received.IsZero() {
		received = time.Now().UTC()
	}
	member := fmt.Sprintf("%016d", id)
	retained := "0"
	if event.Retained {
		retained = "1"
	}
	_, err = s.client.TxPipelined(ctx, func(pipe redis.Pipeliner) error {
		pipe.HSet(ctx, s.prefix+":"+member,
			"topic", event.Topic,
			"payload", event.Payload,
			"qos", int(event.QoS),
			"retained", retained,
			"received_at", received.Format(time.RFC3339Nano),
		)
		pipe.ZAdd(ctx, s.prefix+":bytime", &redis.Z{
			Score:  float64(received.UnixMilli()),
			Member: member,
		})
		return nil
	})
	return err
}

func (s *redisStore) List(query Query) ([]Event, error) {
	limit := normalizeLimit(query)
	var topicPattern *regexp.Regexp
	if query.Topic != "" {
		pattern, err := mqttFilterToRegex(query.Topic)
		if err != nil {
			return nil, err
		}
		topicPattern, err = regexp.Compile(pattern)
		if err != nil {
			return nil, err
		}
	}

	minScore := "-inf"
	maxScore := "+inf"
	if query.From != nil {
		minScore = strconv.FormatInt(query.From.UnixMilli(), 10)
	}
	if query.To != nil {
		maxScore = strconv.FormatInt(query.To.UnixMilli(), 10)
	}

	ctx := context.Background()
	matched := make([]Event, 0)
	var offset int64
	for len(matched) < limit {
		members, err := s.client.ZRangeByScore(ctx, s.prefix+":bytime", &redis.ZRangeBy{
			Min:    minScore,
			Max:    maxScore,
			Offset: offset,
			Count:  redisPageSize,
		}).Result()
		if err != nil {
			return nil, err
		}
		if len(members) == 0 {
			break
		}
		offset += int64(len(members))
		for _, member := range members {
			event, err := s.load(ctx, member)
			if err != nil {
				return nil, err
			}
			if topicPattern != nil && !topicPattern.MatchString(event.Topic) {
				continue
			}
			matched = append(matched, event)
			if len(matched) >= limit {
				break
			}
		}
		if len(members) < redisPageSize {
			break
		}
	}
	return matched, nil
}

func (s *redisStore) load(ctx context.Context, member string) (Event, error) {
	fields, err := s.client.HGetAll(ctx, s.prefix+":"+member).Result()
	if err != nil {
		return Event{}, err
	}
	id, err := strconv.ParseInt(member, 10, 64)
	if err != nil {
		return Event{}, err
	}
	qos, _ := strconv.Atoi(fields["qos"])
	if qos < 0 {
		qos = 0
	}
	if qos > 2 {
		qos = 2
	}
	received, err := time.Parse(time.RFC3339Nano, fields["received_at"])
	if err != nil {
		received = time.Time{}
	}
	return Event{
		ID:         id,
		Topic:      fields["topic"],
		Payload:    fields["payload"],
		QoS:        byte(qos),
		Retained:   fields["retained"] == "1",
		ReceivedAt: received,
	}, nil
}
