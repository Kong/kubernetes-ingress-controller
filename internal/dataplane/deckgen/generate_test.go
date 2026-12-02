package deckgen

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/go-logr/zapr"
	"github.com/kong/go-database-reconciler/pkg/file"
	"github.com/kong/go-kong/kong"
	"github.com/samber/lo"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"

	"github.com/kong/kubernetes-ingress-controller/v3/internal/adminapi"
	"github.com/kong/kubernetes-ingress-controller/v3/internal/dataplane/kongstate"
	"github.com/kong/kubernetes-ingress-controller/v3/internal/versions"
	managercfg "github.com/kong/kubernetes-ingress-controller/v3/pkg/manager/config"
)

func TestToDeckContent(t *testing.T) {
	testCases := []struct {
		name     string
		params   GenerateDeckContentParams
		input    *kongstate.KongState
		expected *file.Content
	}{
		{
			name:   "empty",
			params: GenerateDeckContentParams{},
			input:  &kongstate.KongState{},
			expected: &file.Content{
				FormatVersion: versions.DeckFileFormatVersion,
			},
		},
		{
			name: "empty, generate stub entity",
			params: GenerateDeckContentParams{
				AppendStubEntityWhenConfigEmpty: true,
			},
			input: &kongstate.KongState{},
			expected: &file.Content{
				FormatVersion: versions.DeckFileFormatVersion,
				Upstreams: []file.FUpstream{
					{
						Upstream: kong.Upstream{
							Name: lo.ToPtr(StubUpstreamName),
						},
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := ToDeckContent(t.Context(), zapr.NewLogger(zap.NewNop()), tc.input, tc.params)
			require.NoError(t, err)
			require.Equal(t, tc.expected, result)
		})
	}
}

// A KongPlugin that explicitly asks for an empty identity_realms must keep it:
// key-auth rejects the schema default when principals are enabled (FTI-8081).
func TestToDeckContent_KeepsEmptyIdentityRealms(t *testing.T) {
	const keyAuthSchema = `{
		"fields": [{
			"config": {
				"type": "record",
				"fields": [{
					"identity_realms": {
						"type": "set",
						"elements": {
							"type": "record",
							"fields": [
								{ "scope": { "type": "string" } },
								{ "id": { "type": "string" } },
								{ "region": { "type": "string" } }
							]
						},
						"default": [ { "scope": "cp", "region": null, "id": null } ]
					}
				}, {
					"principals": {
						"type": "record",
						"fields": [
							{ "enabled": { "type": "boolean", "default": false } },
							{ "directory": { "type": "string", "default": "default" } }
						]
					}
				}]
			}
		}]
	}`

	var schema map[string]any
	require.NoError(t, json.Unmarshal([]byte(keyAuthSchema), &schema))

	state := &kongstate.KongState{
		Plugins: []kongstate.Plugin{
			{
				Plugin: kong.Plugin{
					Name: kong.String("key-auth"),
					Config: kong.Configuration{
						"identity_realms": []any{},
						"principals": map[string]any{
							"enabled":   true,
							"directory": "my-dir",
						},
					},
				},
			},
		},
	}

	content, err := ToDeckContent(t.Context(), zapr.NewLogger(zap.NewNop()), state, GenerateDeckContentParams{
		PluginSchemas: &mockPluginSchemaStore{schema: schema},
	})
	require.NoError(t, err)

	require.Len(t, content.Plugins, 1)
	realms, err := json.Marshal(content.Plugins[0].Config["identity_realms"])
	require.NoError(t, err)
	t.Logf("identity_realms sent to the control plane: %s", realms)

	require.Equal(t, []any{}, content.Plugins[0].Config["identity_realms"])
}

// stateWithManyPlugins returns a KongState with plugins attached to services, routes and globally.
func stateWithManyPlugins() *kongstate.KongState {
	plugin := func(name string) kong.Plugin {
		return kong.Plugin{Name: kong.String(name)}
	}
	state := &kongstate.KongState{}
	for i := range 5 {
		state.Services = append(state.Services, kongstate.Service{
			Service: kong.Service{Name: kong.String(fmt.Sprintf("svc-%d", i))},
			Plugins: []kong.Plugin{plugin("plugin-a"), plugin("plugin-b")},
			Routes: []kongstate.Route{
				{
					Route:   kong.Route{Name: kong.String(fmt.Sprintf("route-%d", i))},
					Plugins: []kong.Plugin{plugin("plugin-c")},
				},
			},
		})
		state.Plugins = append(state.Plugins, kongstate.Plugin{Plugin: plugin("plugin-d")})
	}
	return state
}

func TestToDeckContent_PluginSchemaErrors(t *testing.T) {
	const pluginsCount = 5 * (2 + 1 + 1)

	testCases := []struct {
		name                string
		schemaErr           error
		expectAbort         bool
		expectedSchemaCalls int
	}{
		{
			name:                "dial error aborts after the first schema request",
			schemaErr:           fmt.Errorf("making HTTP request: %w", &net.OpError{Op: "dial", Net: "tcp", Err: errors.New("i/o timeout")}),
			expectAbort:         true,
			expectedSchemaCalls: 1,
		},
		{
			name:                "context deadline exceeded aborts after the first schema request",
			schemaErr:           context.DeadlineExceeded,
			expectAbort:         true,
			expectedSchemaCalls: 1,
		},
		{
			name:                "context canceled aborts after the first schema request",
			schemaErr:           context.Canceled,
			expectAbort:         true,
			expectedSchemaCalls: 1,
		},
		{
			name:                "API error (Admin API reachable) does not abort",
			schemaErr:           kong.NewAPIError(http.StatusNotFound, "Not found"),
			expectAbort:         false,
			expectedSchemaCalls: pluginsCount,
		},
		{
			name:                "other error does not abort",
			schemaErr:           errors.New("failed to decode schema"),
			expectAbort:         false,
			expectedSchemaCalls: pluginsCount,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			schemas := &failingPluginSchemaStore{err: tc.schemaErr}
			content, err := ToDeckContent(t.Context(), zapr.NewLogger(zap.NewNop()), stateWithManyPlugins(), GenerateDeckContentParams{
				PluginSchemas: schemas,
			})
			require.Equal(t, tc.expectedSchemaCalls, schemas.calls)
			if tc.expectAbort {
				require.ErrorIs(t, err, ErrAdminAPIUnavailable)
				require.ErrorIs(t, err, tc.schemaErr)
				require.Nil(t, content)
				return
			}
			require.NoError(t, err)
			require.NotNil(t, content)
			require.Len(t, content.Services, 5)
			require.Len(t, content.Plugins, 5)
		})
	}
}

// TestToDeckContent_UnreachableAdminAPI uses a real Kong client pointed at a closed server
// to ensure that transport errors returned by go-kong are recognized as Admin API unavailability.
func TestToDeckContent_UnreachableAdminAPI(t *testing.T) {
	server := httptest.NewServer(http.NotFoundHandler())
	serverURL := server.URL
	server.Close()

	kongClient, err := adminapi.NewKongAPIClient(serverURL, managercfg.AdminAPIClientConfig{}, "")
	require.NoError(t, err)

	schemas := &countingPluginSchemaStore{client: kongClient}
	_, err = ToDeckContent(t.Context(), zapr.NewLogger(zap.NewNop()), stateWithManyPlugins(), GenerateDeckContentParams{
		PluginSchemas: schemas,
	})
	require.ErrorIs(t, err, ErrAdminAPIUnavailable)
	require.Equal(t, 1, schemas.calls)
}

func TestFillPlugin(t *testing.T) {
	testCases := []struct {
		name          string
		plugin        *file.FPlugin
		schemas       PluginSchemaStore
		expected      *file.FPlugin
		expectedError error
	}{
		{
			// NOTE: This would fail for go-kong v0.67.0 and older, where
			// FillPluginsDefaults nulled a json-typed config field that holds a
			// JSON object (e.g. the ai-mcp-proxy plugin's tool.request_body),
			// while a json-typed field holding a JSON array (tool.parameters)
			// was preserved. See https://github.com/Kong/go-kong/pull/625.
			name: "json-typed config field holding an object is preserved",
			plugin: &file.FPlugin{
				Plugin: kong.Plugin{
					Name: lo.ToPtr("ai-mcp-proxy"),
					Config: kong.Configuration{
						"tools": []any{
							map[string]any{
								"name": "create-issue",
								"parameters": []any{
									map[string]any{"name": "updateHistory", "in": "query"},
								},
								"request_body": map[string]any{
									"content": map[string]any{
										"application/json": map[string]any{
											"schema": map[string]any{"type": "object"},
										},
									},
								},
							},
						},
					},
				},
			},
			schemas: &mockPluginSchemaStore{
				map[string]any{
					"fields": []any{
						map[string]any{
							"config": map[string]any{
								"type": "record",
								"fields": []any{
									map[string]any{
										"tools": map[string]any{
											"type":     "array",
											"required": false,
											"elements": map[string]any{
												"type": "record",
												"fields": []any{
													map[string]any{"name": map[string]any{"type": "string", "required": false}},
													map[string]any{"parameters": map[string]any{"type": "json"}},
													map[string]any{"request_body": map[string]any{"type": "json"}},
												},
											},
										},
									},
								},
							},
						},
					},
				},
			},
			expected: &file.FPlugin{
				Plugin: kong.Plugin{
					Name: lo.ToPtr("ai-mcp-proxy"),
					Protocols: []*string{
						lo.ToPtr("http"),
						lo.ToPtr("https"),
					},
					Enabled: lo.ToPtr(true),
					Config: kong.Configuration{
						"tools": []any{
							kong.Configuration{
								"name": "create-issue",
								"parameters": []any{
									map[string]any{"name": "updateHistory", "in": "query"},
								},
								"request_body": map[string]any{
									"content": map[string]any{
										"application/json": map[string]any{
											"schema": map[string]any{"type": "object"},
										},
									},
								},
							},
						},
					},
				},
			},
		},
		{
			name: "Required field provided for plugin",
			plugin: &file.FPlugin{
				Plugin: kong.Plugin{
					Name: lo.ToPtr("plugin"),
					Config: kong.Configuration{
						"endpoint": "https://example.com",
					},
				},
			},
			schemas: &mockPluginSchemaStore{
				map[string]any{
					"fields": []any{
						map[string]any{
							"protocols": map[string]any{
								"elements": map[string]any{
									"type": "string",
									"one_of": []any{
										"grpc",
										"grpcs",
										"http",
										"https",
									},
								},
								"description": "A set of strings representing HTTP protocols.",
								"type":        "set",
								"default": []any{
									"grpc",
									"grpcs",
									"http",
									"https",
								},
								"required": true,
							},
						},
						map[string]any{
							"config": map[string]any{
								"type": "record",
								"fields": []any{
									map[string]any{
										"endpoint": map[string]any{
											"type":          "string",
											"required":      true,
											"description":   "A string representing a URL, such as https://example.com/path/to/resource?q=search.",
											"referenceable": true,
										},
									},
								},
							},
						},
					},
				},
			},
			expected: &file.FPlugin{
				Plugin: kong.Plugin{
					Name: lo.ToPtr("plugin"),
					Protocols: []*string{
						lo.ToPtr("grpc"),
						lo.ToPtr("grpcs"),
						lo.ToPtr("http"),
						lo.ToPtr("https"),
					},
					Enabled: lo.ToPtr(true),
					Config: kong.Configuration{
						"endpoint": "https://example.com",
					},
				},
			},
		},
		{
			name: "Required field not provided for plugin gets filled in with nil",
			plugin: &file.FPlugin{
				Plugin: kong.Plugin{
					Name: lo.ToPtr("plugin"),
				},
			},
			schemas: &mockPluginSchemaStore{
				map[string]any{
					"fields": []any{
						map[string]any{
							"protocols": map[string]any{
								"elements": map[string]any{
									"type": "string",
									"one_of": []any{
										"grpc",
										"grpcs",
										"http",
										"https",
									},
								},
								"description": "A set of strings representing HTTP protocols.",
								"type":        "set",
								"default": []any{
									"grpc",
									"grpcs",
									"http",
									"https",
								},
								"required": true,
							},
						},
						map[string]any{
							"config": map[string]any{
								"type": "record",
								"fields": []any{
									map[string]any{
										"endpoint": map[string]any{
											"type":          "string",
											"required":      true,
											"description":   "A string representing a URL, such as https://example.com/path/to/resource?q=search.",
											"referenceable": true,
										},
									},
								},
							},
						},
					},
				},
			},
			expected: &file.FPlugin{
				Plugin: kong.Plugin{
					Name: lo.ToPtr("plugin"),
					Protocols: []*string{
						lo.ToPtr("grpc"),
						lo.ToPtr("grpcs"),
						lo.ToPtr("http"),
						lo.ToPtr("https"),
					},
					Enabled: lo.ToPtr(true),
					Config: kong.Configuration{
						"endpoint": nil,
					},
				},
			},
		},
		{
			// NOTE: This would fail for go-kong v0.52.0 and older.
			name: "OpenTelemetry plugin for Gateway 3.7.x",
			plugin: &file.FPlugin{
				Plugin: kong.Plugin{
					Name: lo.ToPtr("opentelemetry"),
				},
			},
			schemas: &mockPluginSchemaStore{
				schema: map[string]any{
					"fields": []any{
						map[string]any{
							"protocols": map[string]any{
								"elements": map[string]any{
									"type": "string",
									"one_of": []any{
										"grpc",
										"grpcs",
										"http",
										"https",
									},
								},
								"description": "A set of strings representing HTTP protocols.",
								"type":        "set",
								"default": []any{
									"grpc",
									"grpcs",
									"http",
									"https",
								},
								"required": true,
							},
						},
						map[string]any{
							"config": map[string]any{
								"type": "record",
								"fields": []any{
									map[string]any{
										"endpoint": map[string]any{
											"type":          "string",
											"required":      true,
											"description":   "A string representing a URL, such as https://example.com/path/to/resource?q=search.",
											"referenceable": true,
										},
									},
									map[string]any{
										"headers": map[string]any{
											"description": "The custom headers to be added in the HTTP request sent to the OTLP server. This setting is useful for adding the authentication headers (token) for the APM backend.",
											"type":        "map",
											"values": map[string]any{
												"type":          "string",
												"referenceable": true,
											},
											"keys": map[string]any{
												"type":        "string",
												"description": "A string representing an HTTP header name.",
											},
										},
									},
									map[string]any{
										"resource_attributes": map[string]any{
											"type": "map",
											"keys": map[string]any{
												"type":     "string",
												"required": true,
											},
											"values": map[string]any{
												"type":     "string",
												"required": true,
											},
											"description": "Attributes to add to the OpenTelemetry resource object, following the spec for Semantic Attributes. \nThe following attributes are automatically added:\n- \"service.name\": The name of the service (default:'kong').\n-'service.version': The version of Kong Gateway.\n-'service.instance.id': The node ID of Kong Gateway.\n\nYou can use this property to override default attribute values. For example, to override the default for'service.name', you can specify'{ \"service.name\": \"my-service\" }'.",
										},
									},
									map[string]any{
										"queue": map[string]any{
											"type": "record",
											"fields": []any{
												map[string]any{
													"max_batch_size": map[string]any{
														"type": "integer",
														"between": []any{
															1,
															1000000,
														},
														"default":     1,
														"description": "Maximum number of entries that can be processed at a time.",
													},
												},
												map[string]any{
													"max_coalescing_delay": map[string]any{
														"type": "number",
														"between": []any{
															0,
															3600,
														},
														"default":     1,
														"description": "Maximum number of (fractional) seconds to elapse after the first entry was queued before the queue starts calling the handler.",
													},
												},
												map[string]any{
													"max_entries": map[string]any{
														"type": "integer",
														"between": []any{
															1,
															1000000,
														},
														"default":     10000,
														"description": "Maximum number of entries that can be waiting on the queue.",
													},
												},
												map[string]any{
													"max_bytes": map[string]any{
														"type":        "integer",
														"description": "Maximum number of bytes that can be waiting on a queue, requires string content.",
													},
												},
												map[string]any{
													"max_retry_time": map[string]any{
														"type":        "number",
														"default":     60,
														"description": "Time in seconds before the queue gives up calling a failed handler for a batch.",
													},
												},
												map[string]any{
													"initial_retry_delay": map[string]any{
														"type": "number",
														"between": []any{
															0.001,
															1000000,
														},
														"default":     0.01,
														"description": "Time in seconds before the initial retry is made for a failing batch.",
													},
												},
												map[string]any{
													"max_retry_delay": map[string]any{
														"type": "number",
														"between": []any{
															0.001,
															1000000,
														},
														"default":     60,
														"description": "Maximum time in seconds between retries, caps exponential backoff.",
													},
												},
											},
											"default": map[string]any{
												"max_batch_size": 200,
											},
											"required": true,
										},
									},
									map[string]any{
										"batch_span_count": map[string]any{
											"description": "The number of spans to be sent in a single batch.",
											"type":        "integer",
											"deprecation": map[string]any{
												"old_default":        200,
												"removal_in_version": "4.0",
												"message":            "opentelemetry: config.batch_span_count is deprecated, please use config.queue.max_batch_size instead",
											},
										},
									},
									map[string]any{
										"batch_flush_delay": map[string]any{
											"description": "The delay, in seconds, between two consecutive batches.",
											"type":        "integer",
											"deprecation": map[string]any{
												"old_default":        3,
												"removal_in_version": "4.0",
												"message":            "opentelemetry: config.batch_flush_delay is deprecated, please use config.queue.max_coalescing_delay instead",
											},
										},
									},
									map[string]any{
										"connect_timeout": map[string]any{
											"type":        "integer",
											"description": "An integer representing a timeout in milliseconds. Must be between 0 and 2^31-2.",
											"default":     1000,
											"between": []any{
												0,
												2147483646,
											},
										},
									},
									map[string]any{
										"send_timeout": map[string]any{
											"type":        "integer",
											"description": "An integer representing a timeout in milliseconds. Must be between 0 and 2^31-2.",
											"default":     5000,
											"between": []any{
												0,
												2147483646,
											},
										},
									},
									map[string]any{
										"read_timeout": map[string]any{
											"type":        "integer",
											"description": "An integer representing a timeout in milliseconds. Must be between 0 and 2^31-2.",
											"default":     5000,
											"between": []any{
												0,
												2147483646,
											},
										},
									},
									map[string]any{
										"http_response_header_for_traceid": map[string]any{
											"description": "Specifies a custom header for the'trace_id'. If set, the plugin sets the corresponding header in the response.",
											"type":        "string",
										},
									},
									map[string]any{
										"header_type": map[string]any{
											"deprecation": map[string]any{
												"old_default":        "preserve",
												"removal_in_version": "4.0",
												"message":            "opentelemetry: config.header_type is deprecated, please use config.propagation options instead",
											},
											"one_of": []any{
												"preserve",
												"ignore",
												"b3",
												"b3-single",
												"w3c",
												"jaeger",
												"ot",
												"aws",
												"gcp",
												"datadog",
											},
											"type":        "string",
											"description": "All HTTP requests going through the plugin are tagged with a tracing HTTP request. This property codifies what kind of tracing header the plugin expects on incoming requests.",
											"default":     "preserve",
											"required":    false,
										},
									},
									map[string]any{
										"sampling_rate": map[string]any{
											"between": []any{
												0,
												1,
											},
											"description": "Tracing sampling rate for configuring the probability-based sampler. When set, this value supersedes the global'tracing_sampling_rate' setting from kong.conf.",
											"type":        "number",
											"required":    false,
										},
									},
									map[string]any{
										"propagation": map[string]any{
											"type": "record",
											"fields": []any{
												map[string]any{
													"extract": map[string]any{
														"description": "Header formats used to extract tracing context from incoming requests. If multiple values are specified, the first one found will be used for extraction. If left empty, Kong will not extract any tracing context information from incoming requests and generate a trace with no parent and a new trace ID.",
														"type":        "array",
														"elements": map[string]any{
															"type": "string",
															"one_of": []any{
																"ot",
																"w3c",
																"datadog",
																"b3",
																"gcp",
																"jaeger",
																"aws",
															},
														},
													},
												},
												map[string]any{
													"clear": map[string]any{
														"description": "Header names to clear after context extraction. This allows to extract the context from a certain header and then remove it from the request, useful when extraction and injection are performed on different header formats and the original header should not be sent to the upstream. If left empty, no headers are cleared.",
														"type":        "array",
														"elements": map[string]any{
															"type": "string",
														},
													},
												},
												map[string]any{
													"inject": map[string]any{
														"description": "Header formats used to inject tracing context. The value 'preserve' will use the same header format as the incoming request. If multiple values are specified, all of them will be used during injection. If left empty, Kong will not inject any tracing context information in outgoing requests.",
														"type":        "array",
														"elements": map[string]any{
															"type": "string",
															"one_of": []any{
																"preserve",
																"ot",
																"w3c",
																"datadog",
																"b3",
																"gcp",
																"b3-single",
																"jaeger",
																"aws",
															},
														},
													},
												},
												map[string]any{
													"default_format": map[string]any{
														"description": "The default header format to use when extractors did not match any format in the incoming headers and'inject' is configured with the value:'preserve'. This can happen when no tracing header was found in the request, or the incoming tracing header formats were not included in'extract'.",
														"one_of": []any{
															"ot",
															"w3c",
															"datadog",
															"b3",
															"gcp",
															"b3-single",
															"jaeger",
															"aws",
														},
														"type":     "string",
														"required": true,
													},
												},
											},
											"default": map[string]any{
												"default_format": "w3c",
											},
											"required": true,
										},
									},
								},
								"required": true,
							},
						},
					},
					"entity_checks": []any{},
				},
			},
			expected: &file.FPlugin{
				Plugin: kong.Plugin{
					Name: lo.ToPtr("opentelemetry"),
					Protocols: []*string{
						lo.ToPtr("grpc"),
						lo.ToPtr("grpcs"),
						lo.ToPtr("http"),
						lo.ToPtr("https"),
					},
					Enabled: lo.ToPtr(true),
					Config: kong.Configuration{
						"endpoint":                         nil,
						"batch_flush_delay":                nil,
						"batch_span_count":                 nil,
						"connect_timeout":                  float64(1000),
						"header_type":                      "preserve",
						"headers":                          nil,
						"http_response_header_for_traceid": nil,
						"propagation": map[string]any{
							"clear":          nil,
							"default_format": "w3c",
							"extract":        nil,
							"inject":         nil,
						},
						"queue": map[string]any{
							"initial_retry_delay":  float64(0.01),
							"max_batch_size":       float64(200),
							"max_bytes":            nil,
							"max_coalescing_delay": float64(1),
							"max_entries":          float64(10000),
							"max_retry_delay":      float64(60),
							"max_retry_time":       float64(60),
						},
						"read_timeout":        float64(5000),
						"resource_attributes": nil,
						"sampling_rate":       nil,
						"send_timeout":        float64(5000),
					},
				},
			},
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			plugin := tc.plugin.DeepCopy()
			err := fillPlugin(t.Context(), plugin, tc.schemas)
			if tc.expectedError != nil {
				require.EqualError(t, err, tc.expectedError.Error())
			} else {
				require.NoError(t, err)
				require.Equal(t, tc.expected, plugin)
			}
		})
	}
}

type mockPluginSchemaStore struct {
	schema map[string]any
}

func (m *mockPluginSchemaStore) Schema(_ context.Context, _ string) (map[string]any, error) {
	return m.schema, nil
}

type failingPluginSchemaStore struct {
	err   error
	calls int
}

func (m *failingPluginSchemaStore) Schema(_ context.Context, _ string) (map[string]any, error) {
	m.calls++
	return nil, m.err
}

type countingPluginSchemaStore struct {
	client *kong.Client
	calls  int
}

func (m *countingPluginSchemaStore) Schema(ctx context.Context, pluginName string) (map[string]any, error) {
	m.calls++
	return m.client.Plugins.GetFullSchema(ctx, &pluginName)
}
