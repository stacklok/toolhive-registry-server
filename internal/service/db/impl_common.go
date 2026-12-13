package database

import (
	"context"
	"fmt"

	"github.com/stacklok/toolhive-core/audit"
)

// CheckReadiness checks if the service is ready to serve requests
func (s *dbService) CheckReadiness(ctx context.Context) error {
	err := s.pool.Ping(ctx)
	if err != nil {
		return fmt.Errorf("failed to ping database: %w", err)
	}
	return nil
}

// requestID returns the request id the HTTP layer stored in ctx, or "" when
// there is none. It is only used to correlate service log lines with audit
// events and the X-Request-ID response header.
func requestID(ctx context.Context) string {
	id, _ := audit.RequestIDFromContext(ctx)
	return id
}
