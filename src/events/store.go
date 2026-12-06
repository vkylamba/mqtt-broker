package events

import (
	"database/sql"
	"errors"
	"fmt"
	"os"
	"regexp"
	"strconv"
	"time"

	_ "github.com/lib/pq"
)

const defaultTable = "mqtt_events"

var ErrNotConfigured = errors.New("event store is not configured")

var tableNamePattern = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

type Event struct {
	ID         int64     `json:"id"`
	Topic      string    `json:"topic"`
	Payload    string    `json:"payload"`
	QoS        byte      `json:"qos"`
	Retained   bool      `json:"retained"`
	ReceivedAt time.Time `json:"receivedAt"`
}

type Query struct {
	From       *time.Time
	To         *time.Time
	Topic      string
	Limit      int
	DefaultMax int
}

type eventBackend interface {
	Insert(Event) error
	List(Query) ([]Event, error)
}

type Store struct {
	backend eventBackend
}

type postgresStore struct {
	db    *sql.DB
	table string
}

func OpenFromEnv() (*Store, error) {
	if os.Getenv("POSTGRES_HOST") != "" {
		backend, err := openPostgres()
		if err != nil {
			return nil, err
		}
		return &Store{backend: backend}, nil
	}
	if redisConfigured() {
		backend, err := openRedis()
		if err != nil {
			return nil, err
		}
		return &Store{backend: backend}, nil
	}
	return nil, ErrNotConfigured
}

func (s *Store) Insert(event Event) error {
	return s.backend.Insert(event)
}

func (s *Store) List(query Query) ([]Event, error) {
	query.Limit = normalizeLimit(query)
	return s.backend.List(query)
}

func openPostgres() (*postgresStore, error) {
	host := os.Getenv("POSTGRES_HOST")

	port := os.Getenv("POSTGRES_PORT")
	if port == "" {
		port = "5432"
	}
	user := os.Getenv("POSTGRES_USER")
	if user == "" {
		user = "postgres"
	}
	dbName := os.Getenv("POSTGRES_DB")
	if dbName == "" {
		dbName = "postgres"
	}
	sslMode := os.Getenv("POSTGRES_SSLMODE")
	if sslMode == "" {
		sslMode = "disable"
	}
	table := os.Getenv("EVENTS_TABLE")
	if table == "" {
		table = defaultTable
	}
	if !tableNamePattern.MatchString(table) {
		return nil, fmt.Errorf("EVENTS_TABLE %q is not a plain identifier", table)
	}

	dsn := fmt.Sprintf(
		"host=%s port=%s user=%s password=%s dbname=%s sslmode=%s",
		host, port, user, os.Getenv("POSTGRES_PASSWORD"), dbName, sslMode,
	)
	db, err := sql.Open("postgres", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(5)
	db.SetMaxIdleConns(2)
	db.SetConnMaxLifetime(30 * time.Minute)

	var pingErr error
	for attempt := 1; attempt <= 12; attempt++ {
		pingErr = db.Ping()
		if pingErr == nil {
			break
		}
		time.Sleep(5 * time.Second)
	}
	if pingErr != nil {
		_ = db.Close()
		return nil, fmt.Errorf("connect: %w", pingErr)
	}

	store := &postgresStore{db: db, table: table}
	if err := store.ensureSchema(); err != nil {
		_ = db.Close()
		return nil, err
	}
	return store, nil
}

func (s *postgresStore) ensureSchema() error {
	table := quoteIdent(s.table)
	statements := []string{
		fmt.Sprintf(`CREATE TABLE IF NOT EXISTS %s (
			id BIGSERIAL PRIMARY KEY,
			topic TEXT NOT NULL,
			payload TEXT NOT NULL,
			qos SMALLINT NOT NULL,
			retained BOOLEAN NOT NULL DEFAULT FALSE,
			received_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
		)`, table),
		fmt.Sprintf(`CREATE INDEX IF NOT EXISTS %s ON %s (received_at, id)`, quoteIdent(s.table+"_received_at_idx"), table),
		fmt.Sprintf(`CREATE INDEX IF NOT EXISTS %s ON %s (topic)`, quoteIdent(s.table+"_topic_idx"), table),
	}
	for _, statement := range statements {
		if _, err := s.db.Exec(statement); err != nil {
			return err
		}
	}
	return nil
}

func (s *postgresStore) Insert(event Event) error {
	statement := fmt.Sprintf(
		`INSERT INTO %s (topic, payload, qos, retained) VALUES ($1, $2, $3, $4)`,
		quoteIdent(s.table),
	)
	_, err := s.db.Exec(statement, event.Topic, event.Payload, event.QoS, event.Retained)
	return err
}

func normalizeLimit(query Query) int {
	limit := query.Limit
	if limit <= 0 {
		limit = query.DefaultMax
	}
	if limit <= 0 {
		limit = 1000
	}
	if limit > 10000 {
		limit = 10000
	}
	return limit
}

func (s *postgresStore) List(query Query) ([]Event, error) {
	limit := normalizeLimit(query)

	topicRegex := ""
	if query.Topic != "" {
		compiled, err := mqttFilterToRegex(query.Topic)
		if err != nil {
			return nil, err
		}
		topicRegex = compiled
	}

	statement := fmt.Sprintf(`SELECT id, topic, payload, qos, retained, received_at
		FROM %s
		WHERE ($1::timestamptz IS NULL OR received_at >= $1)
		  AND ($2::timestamptz IS NULL OR received_at <= $2)
		  AND ($3::text = '' OR topic ~ $3)
		ORDER BY id ASC
		LIMIT $4`, quoteIdent(s.table))

	rows, err := s.db.Query(statement, nullTime(query.From), nullTime(query.To), topicRegex, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	events := make([]Event, 0)
	for rows.Next() {
		var event Event
		var qos int
		if err := rows.Scan(&event.ID, &event.Topic, &event.Payload, &qos, &event.Retained, &event.ReceivedAt); err != nil {
			return nil, err
		}
		if qos < 0 {
			qos = 0
		}
		if qos > 2 {
			qos = 2
		}
		event.QoS = byte(qos)
		events = append(events, event)
	}
	return events, rows.Err()
}

func quoteIdent(name string) string {
	return `"` + name + `"`
}

func nullTime(value *time.Time) interface{} {
	if value == nil {
		return nil
	}
	return *value
}

func ParseLimit(raw string, fallback int) (int, error) {
	if raw == "" {
		return fallback, nil
	}
	limit, err := strconv.Atoi(raw)
	if err != nil || limit < 1 {
		return 0, fmt.Errorf("limit must be a positive integer")
	}
	return limit, nil
}
