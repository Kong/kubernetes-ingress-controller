package translator

import (
	"context"
	"testing"
	"time"

	"github.com/kong/go-kong/kong"
	"github.com/stretchr/testify/require"
)

// blockingSchemaService blocks every call until the context is done.
type blockingSchemaService struct{}

func (blockingSchemaService) Get(ctx context.Context, _ string) (kong.Schema, error) {
	<-ctx.Done()
	return nil, ctx.Err()
}

func (blockingSchemaService) Validate(ctx context.Context, _ kong.EntityType, _ any) (bool, string, error) {
	<-ctx.Done()
	return false, "", ctx.Err()
}

func TestWithRequestTimeout(t *testing.T) {
	t.Run("zero timeout returns the schema service as is", func(t *testing.T) {
		s := blockingSchemaService{}
		require.Equal(t, s, withRequestTimeout(s, 0))
	})

	t.Run("each request is bounded by the timeout", func(t *testing.T) {
		const timeout = 50 * time.Millisecond
		s := withRequestTimeout(blockingSchemaService{}, timeout)

		start := time.Now()
		_, err := s.Get(t.Context(), "foo")
		require.ErrorIs(t, err, context.DeadlineExceeded)

		_, _, err = s.Validate(t.Context(), "foo", map[string]any{})
		require.ErrorIs(t, err, context.DeadlineExceeded)

		require.Less(t, time.Since(start), 10*timeout, "requests should not block beyond the timeout")
	})
}
