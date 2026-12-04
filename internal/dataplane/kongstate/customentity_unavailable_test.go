package kongstate

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/http"
	"strings"
	"testing"

	"github.com/go-logr/logr"
	"github.com/kong/go-kong/kong"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	apiextensionsv1 "k8s.io/apiextensions-apiserver/pkg/apis/apiextensions/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"

	configurationv1alpha1 "github.com/kong/kubernetes-configuration/v2/api/configuration/v1alpha1"

	"github.com/kong/kubernetes-ingress-controller/v3/internal/annotations"
	"github.com/kong/kubernetes-ingress-controller/v3/internal/dataplane/failures"
	"github.com/kong/kubernetes-ingress-controller/v3/internal/store"
)

// countingSchemaService is a SchemaService returning configured errors and counting the calls made to it.
type countingSchemaService struct {
	getErr      error
	validateErr error

	getCalls      int
	validateCalls int
}

func (s *countingSchemaService) Get(_ context.Context, _ string) (kong.Schema, error) {
	s.getCalls++
	if s.getErr != nil {
		return nil, s.getErr
	}
	return kong.Schema{
		"fields": []any{
			map[string]any{"name": map[string]any{"type": "string"}},
		},
	}, nil
}

func (s *countingSchemaService) Validate(_ context.Context, _ kong.EntityType, _ any) (bool, string, error) {
	s.validateCalls++
	if s.validateErr != nil {
		return false, "", s.validateErr
	}
	return true, "", nil
}

func TestKongState_FillCustomEntities_AdminAPIUnavailable(t *testing.T) {
	const entitiesCount = 5
	dialErr := fmt.Errorf("making HTTP request: %w", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("i/o timeout")})

	// Use a distinct entity type for each entity, so that fetching schemas is not short-circuited by the cache
	// of schemas of already translated entity types.
	customEntities := lo.Times(entitiesCount, func(i int) *configurationv1alpha1.KongCustomEntity {
		return &configurationv1alpha1.KongCustomEntity{
			TypeMeta: customEntityTypeMeta,
			ObjectMeta: metav1.ObjectMeta{
				Namespace: "default",
				Name:      fmt.Sprintf("entity-%d", i),
			},
			Spec: configurationv1alpha1.KongCustomEntitySpec{
				EntityType:     fmt.Sprintf("custom_type_%d", i),
				ControllerName: annotations.DefaultIngressClass,
				Fields:         apiextensionsv1.JSON{Raw: []byte(`{"name":"foo"}`)},
			},
		}
	})

	testCases := []struct {
		name                  string
		schemaService         *countingSchemaService
		expectedGetCalls      int
		expectedValidateCalls int
		// expectedUnavailableFailures is the number of failures reported without calling the Admin API
		// as it was already found to be unavailable.
		expectedUnavailableFailures int
	}{
		{
			name:                        "fetching schema fails with Admin API unavailable stops further calls",
			schemaService:               &countingSchemaService{getErr: dialErr},
			expectedGetCalls:            1,
			expectedValidateCalls:       0,
			expectedUnavailableFailures: entitiesCount - 1,
		},
		{
			name:                        "validation fails with Admin API unavailable stops further calls",
			schemaService:               &countingSchemaService{validateErr: context.DeadlineExceeded},
			expectedGetCalls:            1,
			expectedValidateCalls:       1,
			expectedUnavailableFailures: entitiesCount - 1,
		},
		{
			name:                        "fetching schema fails with API error does not stop further calls",
			schemaService:               &countingSchemaService{getErr: kong.NewAPIError(http.StatusNotFound, "Not found")},
			expectedGetCalls:            entitiesCount,
			expectedValidateCalls:       0,
			expectedUnavailableFailures: 0,
		},
		{
			name:                        "validation fails with API error does not stop further calls",
			schemaService:               &countingSchemaService{validateErr: kong.NewAPIError(http.StatusInternalServerError, "oops")},
			expectedGetCalls:            entitiesCount,
			expectedValidateCalls:       entitiesCount,
			expectedUnavailableFailures: 0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			s, err := store.NewFakeStore(store.FakeObjects{
				KongCustomEntities: customEntities,
			})
			require.NoError(t, err)
			failuresCollector := failures.NewResourceFailuresCollector(logr.Discard())

			ks := &KongState{}
			ks.FillCustomEntities(t.Context(), logr.Discard(), s, failuresCollector, tc.schemaService, "")

			require.Equal(t, tc.expectedGetCalls, tc.schemaService.getCalls, "unexpected number of schema fetches")
			require.Equal(t, tc.expectedValidateCalls, tc.schemaService.validateCalls, "unexpected number of validations")
			require.Empty(t, ks.CustomEntities, "no custom entity should be translated")

			translationFailures := failuresCollector.PopResourceFailures()
			require.Len(t, translationFailures, entitiesCount, "each custom entity should be reported as failed")
			unavailableFailures := lo.CountBy(translationFailures, func(f failures.ResourceFailure) bool {
				return strings.HasPrefix(f.Message(), "Kong Admin API unavailable")
			})
			require.Equal(t, tc.expectedUnavailableFailures, unavailableFailures)
		})
	}
}
