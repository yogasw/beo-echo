package services

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"io"
	"math/rand"
	"net/http"
	"net/url"
	"path"
	"regexp"
	"strings"
	"time"

	"github.com/andybalholm/brotli"
	"github.com/rs/zerolog/log"

	"beo-echo/backend/src/actions"
	"beo-echo/backend/src/database"
	"beo-echo/backend/src/echo/repositories"
	"beo-echo/backend/src/lib"
	"beo-echo/backend/src/netguard"
	systemConfig "beo-echo/backend/src/systemConfigs"
)

// MockService handles mock response logic
type MockService struct {
	Repo      *repositories.MockRepository
	ActionSvc *actions.ActionService
}

// NewMockService creates a new mock service
func NewMockService(repo *repositories.MockRepository, actionSvc *actions.ActionService) *MockService {
	return &MockService{
		Repo:      repo,
		ActionSvc: actionSvc,
	}
}

// HandleRequest processes an incoming request and returns a mock response or proxies it
// Returns response, error, project ID, execution mode, whether the request matched an endpoint
func (s *MockService) HandleRequest(ctx context.Context, alias, method, reqPath string, req *http.Request) (*http.Response, error, string, database.ProjectMode, bool) {

	if req == nil {
		return createErrorResponse(http.StatusBadRequest, "Invalid request"), nil, "", "", false
	}

	// Find project by alias
	project, err := s.Repo.FindProjectByAlias(alias)
	if err != nil {
		// Get default response for project not found
		return createDefaultJSONResponse(systemConfig.DEFAULT_RESPONSE_PROJECT_NOT_FOUND), nil, "", "", false
	}

	if err := s.ActionSvc.ExecuteBeforeRequestActions(ctx, project.ID, req); err != nil {
		log.Err(err).Msgf("Failed to execute before request actions for project %s", project.ID)
	}

	// Extract the actual API endpoint path
	// Path comes in like "/api/users" or "/users" - we need just the endpoint part
	// First trim any project alias prefix if it exists
	// A mirror instance serves the project from the domain root: path is verbatim
	cleanPath := reqPath
	if project.Alias != lib.MIRROR_PROJECT_ALIAS {
		cleanPath = trimAliasSegment(reqPath, project.Alias)
	}

	// Check project mode
	switch project.Mode {
	case database.ModeMock:
		resp, err, mode, matched := s.handleMockMode(ctx, project, method, cleanPath, req)
		if err := s.ActionSvc.ExecuteAfterRequestActions(ctx, project.ID, req, resp); err != nil {
			log.Err(err).Msgf("Failed to execute after request actions for project %s", project.ID)
		}
		return resp, err, project.ID, mode, matched
	case database.ModeProxy:
		resp, matched, err := s.handleProxyMode(ctx, project, method, cleanPath, req)
		if err := s.ActionSvc.ExecuteAfterRequestActions(ctx, project.ID, req, resp); err != nil {
			log.Err(err).Msgf("Failed to execute after request actions for project %s", project.ID)
		}
		return resp, err, project.ID, project.Mode, matched // Matched is true only if handled by a mock endpoint
	case database.ModeForwarder:
		resp, err := s.handleForwarderMode(ctx, project, method, cleanPath, req)
		if err := s.ActionSvc.ExecuteAfterRequestActions(ctx, project.ID, req, resp); err != nil {
			log.Err(err).Msgf("Failed to execute after request actions for project %s", project.ID)
		}
		return resp, err, project.ID, project.Mode, false // Forwarder requests are always considered "not matched"
	case database.ModeDisabled:
		return createErrorResponse(http.StatusServiceUnavailable, "Service is disabled"), nil, project.ID, project.Mode, false
	default:
		return createErrorResponse(http.StatusInternalServerError, "Invalid project mode"), nil, project.ID, project.Mode, false
	}
}

// handleMockMode generates mock response and returns if the request matched an endpoint
func (s *MockService) handleMockMode(ctx context.Context, project *database.Project, method, path string, req *http.Request) (*http.Response, error, database.ProjectMode, bool) {
	endpoint, err := s.Repo.FindMatchingEndpoint(project.ID, method, path)
	if err != nil {
		// No matching endpoint found - apply project-level delay before returning error
		s.applyDelay(project, nil, nil)

		// Get default response for endpoint not found
		return createDefaultJSONResponse(systemConfig.DEFAULT_RESPONSE_ENDPOINT_NOT_FOUND), nil, database.ModeMock, false
	}

	// Check if endpoint is configured for proxying
	if endpoint.UseProxy && endpoint.ProxyTarget != nil {
		// Apply delays before proxying
		s.applyDelay(project, endpoint, nil)
		// Forward the request to the proxy target
		resp, err := executeProxyRequest(ctx, endpoint.ProxyTarget.URL, method, path, req.URL.RawQuery, req)
		return resp, err, database.ModeProxy, true
	}

	// Get all responses for this endpoint
	responses, err := s.Repo.FindResponsesByEndpointID(endpoint.ID)
	if err != nil || len(responses) == 0 {
		// Apply delays before returning error
		s.applyDelay(project, endpoint, nil)

		// Get default response for no response configured
		return createDefaultJSONResponse(systemConfig.DEFAULT_RESPONSE_NO_RESPONSE_CONFIGURED), nil, database.ModeMock, true
	}

	// Select response based on ResponseMode
	response, ruleErr := selectResponse(endpoint.ID, responses, endpoint.ResponseMode, sequenceOnEnd(endpoint), req)
	if ruleErr != nil {
		// Rule mismatch explicitly
		return createErrorResponse(http.StatusBadRequest, ruleErr.Error()), nil, database.ModeMock, false
	}

	if response == nil {
		// No valid response found based on rules
		return createDefaultJSONResponse(systemConfig.DEFAULT_RESPONSE_NO_RESPONSE_CONFIGURED), nil, database.ModeMock, false
	}

	// Apply delays (response-level delay overrides endpoint-level delay, which overrides project-level delay)
	s.applyDelay(project, endpoint, response)

	// Create and return HTTP response with match indicator
	resp, err := buildMockResponse(*response, req)
	return resp, err, database.ModeMock, true
}

// handleProxyMode checks for mock endpoint first, if not found forwards the request to target
func (s *MockService) handleProxyMode(ctx context.Context, project *database.Project, method, path string, req *http.Request) (*http.Response, bool, error) {
	if project.ActiveProxy == nil {
		return createErrorResponse(http.StatusInternalServerError, "No proxy target configured"), false, nil
	}

	// Check for recursive proxy loops by checking for any header with beo-echo prefix
	for name := range req.Header {
		if strings.HasPrefix(strings.ToLower(name), "beo-echo") {
			return createErrorResponse(http.StatusLoopDetected, "Proxy loop detected: request contains beo-echo header"), false, nil
		}
	}

	// First check if a mock endpoint exists for this request
	endpoint, err := s.Repo.FindMatchingEndpoint(project.ID, method, path)
	if err == nil {
		// Found a matching endpoint, use the mock response
		responses, err := s.Repo.FindResponsesByEndpointID(endpoint.ID)
		if err == nil && len(responses) > 0 {
			// Select response based on ResponseMode
			response, ruleErr := selectResponse(endpoint.ID, responses, endpoint.ResponseMode, sequenceOnEnd(endpoint), req)
			if ruleErr != nil {
				// We don't proxy if it explicitly hit an endpoint but rules mismatched: we fail fast
				return createErrorResponse(http.StatusBadRequest, ruleErr.Error()), false, nil
			}

			if response != nil {
				// Apply delay with proper priority: Response > Endpoint > Project
				s.applyDelay(project, endpoint, response)

				// Create and return HTTP response from mock
				resp, err := buildMockResponse(*response, req)
				if err == nil {
					// Add header to indicate response was mocked
					resp.Header.Set("beo-echo-response-type", "mock")
					return resp, true, nil // True because it was handled by a mock endpoint
				}
			}
		}
	}

	// No matching mock endpoint found or error occurred, forward to target
	// Apply project-level delay before forwarding
	s.applyDelay(project, nil, nil)
	resp, err := executeProxyRequest(ctx, project.ActiveProxy.URL, method, path, req.URL.RawQuery, req)
	if err == nil && resp != nil && resp.Header != nil {
		// Add header to indicate response was proxied
		resp.Header.Set("beo-echo-response-type", "proxy")
	}
	return resp, false, err // False because it was forwarded to target, not handled by a mock
}

// handleForwarderMode always forwards requests to the target without checking for mock endpoints
func (s *MockService) handleForwarderMode(ctx context.Context, project *database.Project, method, path string, req *http.Request) (*http.Response, error) {
	if project.ActiveProxy == nil {
		return createErrorResponse(http.StatusInternalServerError, "No proxy target configured"), nil
	}

	// Check for recursive proxy loops by checking for any header with beo-echo prefix
	for name := range req.Header {
		if strings.HasPrefix(strings.ToLower(name), "beo-echo") {
			return createErrorResponse(http.StatusLoopDetected, "Proxy loop detected: request contains beo-echo header"), nil
		}
	}

	// Use the common executeProxyRequest helper function, but with the path parameter
	// which might differ from req.URL.Path in this context
	// Note: handleForwarderMode always returns false for match status in HandleRequest
	// Apply project-level delay before forwarding
	s.applyDelay(project, nil, nil)

	return executeProxyRequest(ctx, project.ActiveProxy.URL, method, path, req.URL.RawQuery, req)
}

// skippedForwardHeaders lists the request headers that must NOT be passed on to
// the proxy/forwarder target. They all describe the hop between the client and
// beo-echo itself, so repeating them to the target states something that is not
// true of the connection beo-echo is about to open.
//
// X-Forwarded-Proto is the one that bites: beo-echo is fronted by a Caddy that
// listens on plain :80, so every request reaches the backend with
// X-Forwarded-Proto: http even when the client spoke HTTPS. A target that
// enforces TLS reads that header, decides the request was plain HTTP, and
// answers 301 to the very same URL — forever.
var skippedForwardHeaders = map[string]bool{
	"Referer":            true,
	"Forwarded":          true,
	"X-Forwarded-Proto":  true,
	"X-Forwarded-Scheme": true,
	"X-Forwarded-Host":   true,
	"X-Forwarded-Port":   true,
	"X-Real-Ip":          true,
	"Cdn-Loop":           true,
	"True-Client-Ip":     true,
}

// isSkippedForwardHeader reports whether a request header must not be forwarded to the target:
// the fixed list above plus every Cloudflare "CF-*" header (CF-Connecting-IP, CF-Ray,
// CF-IPCountry, CF-Visitor, ...).
//
// They matter when the target is itself behind Cloudflare: a request that arrives with
// CF-Connecting-IP is treated as a double proxy and rejected with error 1000, while the very
// same request without it succeeds.
func isSkippedForwardHeader(name string) bool {
	canonical := http.CanonicalHeaderKey(name)
	return skippedForwardHeaders[canonical] || strings.HasPrefix(canonical, "Cf-")
}

// executeProxyRequest is a common helper function to forward requests to a target URL
// with proper header and body copying. This centralizes the forwarding logic for both
// proxy and forwarder modes.
func executeProxyRequest(ctx context.Context, targetURLString, method, pathStr, queryString string, req *http.Request) (*http.Response, error) {
	// Check for recursive proxy loops by checking for any header with beo-echo prefix
	for name := range req.Header {
		if strings.HasPrefix(strings.ToLower(name), "beo-echo") {
			return createErrorResponse(http.StatusLoopDetected, "Proxy loop detected: request contains beo-echo header"), nil
		}
	}

	targetURL, err := url.Parse(targetURLString)
	if err != nil {
		return createErrorResponse(http.StatusInternalServerError, fmt.Sprintf("Invalid proxy URL: %s", err.Error())), nil
	}

	// Create a new client with desired configuration
	client := &http.Client{
		Timeout: time.Second * 30,
		Transport: &http.Transport{
			TLSClientConfig: &tls.Config{
				InsecureSkipVerify: true, // Disable SSL verification
			},
			// Refuse internal/metadata destinations (SSRF), checked on the
			// resolved IP at dial time.
			DialContext: netguard.DialContext,
		},
		// Never follow redirects: a forwarder must hand the 3xx back to its
		// caller and let the caller decide. Go's default policy would follow
		// up to 10 of them and then fail the whole request with
		// "stopped after 10 redirects", which turns a target's redirect into
		// a 502 here and hides the real response.
		CheckRedirect: func(req *http.Request, via []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}

	// Create new URL for the target
	forwardURL := *targetURL
	// Join the target base path with the requested path
	forwardURL.Path = path.Join(forwardURL.Path, pathStr)
	forwardURL.RawQuery = queryString

	// Read the original request body if present
	var bodyBytes []byte
	if req.Body != nil {
		bodyBytes, err = io.ReadAll(req.Body)
		if err != nil {
			return createErrorResponse(http.StatusBadGateway, fmt.Sprintf("Failed to read request body: %s", err.Error())), nil
		}
		// Restore the original body
		req.Body = io.NopCloser(bytes.NewReader(bodyBytes))
	}

	// Create a new request with all original attributes
	newReq, err := http.NewRequestWithContext(
		ctx, // Use the passed context instead of req.Context()
		method,
		forwardURL.String(),
		bytes.NewReader(bodyBytes),
	)
	if err != nil {
		return createErrorResponse(http.StatusBadGateway, fmt.Sprintf("Failed to create request: %s", err.Error())), nil
	}

	// Copy all headers except the ones that only describe the hop the client
	// made to reach beo-echo (see skippedForwardHeaders / isSkippedForwardHeader).
	for key, values := range req.Header {
		if isSkippedForwardHeader(key) {
			continue
		}
		for _, value := range values {
			newReq.Header.Add(key, value)
		}
	}

	// Set host header to target host
	newReq.Host = targetURL.Host

	// Add loop detection header to prevent recursive proxying
	newReq.Header.Set("beo-echo-loop-detect", "true")

	// Track request time for latency measurement
	startTime := time.Now()

	// Execute the request
	resp, err := client.Do(newReq)
	if err != nil {
		return createErrorResponse(http.StatusBadGateway, fmt.Sprintf("Request error: %s", err.Error())), nil
	}

	latencyMS := time.Since(startTime).Milliseconds()

	// Log the latency in the header for debugging purposes
	// Using a simpler header name without X- prefix
	if resp != nil && resp.Header != nil {
		resp.Header.Set("beo-echo-latency-ms", fmt.Sprintf("%d", latencyMS))
	}

	return resp, nil
}

// Helper functions

// selectResponseWithEndpoint selects a response based on mode and rules with endpoint ID for round-robin
func selectResponseWithEndpoint(endpointID string, responses []database.MockResponse, mode string, req *http.Request) (*database.MockResponse, error) {
	return selectResponse(endpointID, responses, mode, "", req)
}

// sequenceOnEnd reads the "sequence" options from the endpoint's advance config.
func sequenceOnEnd(endpoint *database.MockEndpoint) database.SequenceOnEnd {
	if endpoint == nil || endpoint.AdvanceConfig == "" {
		return ""
	}
	cfg, err := database.ParseEndpointAdvanceConfig(endpoint.AdvanceConfig)
	if err != nil || cfg.Sequence == nil {
		return ""
	}
	return cfg.Sequence.OnEnd
}

// selectResponse selects a response based on mode and rules; seqOnEnd only matters for the sequence mode
func selectResponse(endpointID string, responses []database.MockResponse, mode string, seqOnEnd database.SequenceOnEnd, req *http.Request) (*database.MockResponse, error) {
	// Filter responses by rules first
	validResponses := filterResponsesByRules(responses, req)

	// If the endpoint HAS responses with rules, but none matched, AND there's no fallback:
	// We want to differentiate between "no rules match" vs "no responses available"
	hasRulesConfigured := false
	var fallbackResponses *database.MockResponse

	if len(validResponses) == 0 {
		// If no responses match rules, fallback to all responses
		// search fallback responses
		for _, resp := range responses {
			if len(resp.Rules) > 0 {
				hasRulesConfigured = true
			}

			if len(resp.Rules) == 0 {
				validResponses = append(validResponses, resp)
				continue
			}

			if resp.IsFallback {
				fallbackResponses = &resp
			}
		}
	}

	if len(validResponses) == 0 && fallbackResponses == nil {
		if hasRulesConfigured {
			return nil, fmt.Errorf("rules mismatched: Request does not meet specified rule conditions")
		}
		return nil, nil
	} else if len(validResponses) == 0 && fallbackResponses != nil {
		return fallbackResponses, nil
	}

	// Sort by priority (higher is more important)
	sortByPriority(validResponses)

	// Select based on mode
	switch strings.ToLower(mode) {
	case "static":
		// Return highest priority
		return &validResponses[0], nil
	case "random":
		// Return random response
		return &validResponses[rand.Intn(len(validResponses))], nil
	case "round_robin":
		// Use the actual endpoint ID for round-robin selection
		response := getNextRoundRobinResponse(endpointID, validResponses)
		return &response, nil
	case "sequence":
		response := getNextSequenceResponse(endpointID, validResponses, seqOnEnd)
		return &response, nil
	default:
		// Default to random
		return &validResponses[rand.Intn(len(validResponses))], nil
	}
}

// filterResponsesByRules filters responses that match request rules
func filterResponsesByRules(responses []database.MockResponse, req *http.Request) []database.MockResponse {
	if req == nil {
		return responses
	}

	var validResponses []database.MockResponse
	for _, resp := range responses {
		if matchesRules(resp, req) {
			validResponses = append(validResponses, resp)
		}
	}

	return validResponses
}

// sortByPriority sorts responses by priority (higher first)
func sortByPriority(responses []database.MockResponse) {
	// Simple bubble sort
	for i := 0; i < len(responses)-1; i++ {
		for j := 0; j < len(responses)-i-1; j++ {
			if responses[j].Priority < responses[j+1].Priority {
				responses[j], responses[j+1] = responses[j+1], responses[j]
			}
		}
	}
}

// matchesRules checks if a response matches rules against the request based on rule logic (AND/OR)
func matchesRules(response database.MockResponse, req *http.Request) bool {
	if len(response.Rules) == 0 {
		return true // No rules means always match
	}

	// Default to OR logic if not specified or invalid
	ruleLogic := strings.ToLower(response.RulesLogic)
	if ruleLogic != "and" && ruleLogic != "or" {
		ruleLogic = "or"
	}

	var result bool
	allMatch := true

	for _, rule := range response.Rules {
		switch rule.Type {
		case "header":
			if matchHeaderRule(rule, req) {
				result = true
			} else {
				allMatch = false
			}
		case "query":
			if matchQueryRule(rule, req) {
				result = true
			} else {
				allMatch = false
			}
		case "body":
			if matchBodyRule(rule, req) {
				result = true
			} else {
				allMatch = false
			}
		}
	}

	if ruleLogic == "and" {
		if !allMatch {
			return false
		}
	}

	return result
}

// matchHeaderRule checks if a header rule matches
func matchHeaderRule(rule database.MockRule, req *http.Request) bool {
	headerValue := req.Header.Get(rule.Key)
	return matchRuleValue(rule.Operator, headerValue, rule.Value)
}

// matchQueryRule checks if a query parameter rule matches
func matchQueryRule(rule database.MockRule, req *http.Request) bool {
	queryValue := req.URL.Query().Get(rule.Key)
	return matchRuleValue(rule.Operator, queryValue, rule.Value)
}

// matchBodyRule checks if a body rule matches
func matchBodyRule(rule database.MockRule, req *http.Request) bool {
	// Get body content (this is a simplistic approach; in real-world you'd want to cache)
	if req.Body == nil {
		return false
	}

	// Read body
	bodyBytes, err := io.ReadAll(req.Body)
	if err != nil {
		return false
	}

	// Restore body for subsequent reads
	req.Body = io.NopCloser(bytes.NewBuffer(bodyBytes))

	// For JSON bodies, try to extract nested values
	var bodyData map[string]interface{}
	if err := json.Unmarshal(bodyBytes, &bodyData); err == nil {
		// Try to find nested value
		value, exists := getNestedValueEx(bodyData, rule.Key)

		// Handle has_property operator specifically logic
		if strings.ToLower(rule.Operator) == "has_property" {
			return exists // matchRuleValue will not be used
		}

		if exists {
			// For schema or type matches, we need the raw interface
			return matchRuleValueTyped(rule.Operator, value, rule.Value)
		}
	}

	// Basic operators on full string body if not JSON or property not found
	// Handle has_property gracefully if not JSON
	if strings.ToLower(rule.Operator) == "has_property" {
		return false
	}

	return matchRuleValue(rule.Operator, string(bodyBytes), rule.Value)
}

// matchRuleValue compares string values based on operator
func matchRuleValue(operator, actual, expected string) bool {
	switch strings.ToLower(operator) {
	case "equals":
		return actual == expected
	case "contains":
		return strings.Contains(actual, expected)
	case "regex":
		return matchRegex(actual, expected)
	default:
		return actual == expected // Default to equals
	}
}

// matchRegex reports whether actual matches the pattern anywhere, as Go's regexp
// does; anchor the pattern with ^ and $ for a whole-value match. A pattern that
// does not compile matches nothing rather than failing the request.
func matchRegex(actual, pattern string) bool {
	re, err := regexp.Compile(pattern)
	if err != nil {
		return false
	}
	return re.MatchString(actual)
}

// matchRuleValueTyped handles advanced type checks and schemas
func matchRuleValueTyped(operator string, actual interface{}, expected string) bool {
	switch strings.ToLower(operator) {
	case "matches_type":
		return matchType(actual, expected)
	case "matches_schema":
		return matchSchema(actual, expected)
	case "equals":
		// convert actual to string for equals
		strVal := interfaceToString(actual)
		return strVal == expected
	case "contains":
		// convert actual to string for contains
		strVal := interfaceToString(actual)
		return strings.Contains(strVal, expected)
	case "regex":
		return matchRegex(interfaceToString(actual), expected)
	default:
		strVal := interfaceToString(actual)
		return strVal == expected
	}
}

// interfaceToString converts interface to string
func interfaceToString(val interface{}) string {
	switch v := val.(type) {
	case string:
		return v
	case bool, int, float64:
		return fmt.Sprintf("%v", v)
	case nil:
		return ""
	default:
		bytes, err := json.Marshal(v)
		if err != nil {
			return ""
		}
		return string(bytes)
	}
}

// matchType checks if the underlying interface matches the expected type string
func matchType(actual interface{}, expectedType string) bool {
	expectedType = strings.ToLower(strings.TrimSpace(expectedType))
	switch expectedType {
	case "string":
		_, ok := actual.(string)
		return ok
	case "number":
		_, ok := actual.(float64) // JSON unmarshals numbers to float64
		return ok
	case "boolean":
		_, ok := actual.(bool)
		return ok
	case "array":
		_, ok := actual.([]interface{})
		return ok
	case "object":
		_, ok := actual.(map[string]interface{})
		return ok
	case "null":
		return actual == nil
	default:
		return false
	}
}

// matchSchema deeply compares actual JSON structure with an expected schema structure
func matchSchema(actual interface{}, expectedSchemaStr string) bool {
	var expectedSchema interface{}
	if err := json.Unmarshal([]byte(expectedSchemaStr), &expectedSchema); err != nil {
		return false // Invalid schema JSON provided
	}

	return compareStructures(actual, expectedSchema)
}

// compareStructures recursively validates if actual matches the expected schema
func compareStructures(actual, expected interface{}) bool {
	// If expected is a map/object
	expectedMap, isExpectedMap := expected.(map[string]interface{})
	if isExpectedMap {
		actualMap, isActualMap := actual.(map[string]interface{})
		if !isActualMap {
			return false
		}
		// Verify all keys in expected map exist and match in actual map
		for k, expV := range expectedMap {
			actV, exists := actualMap[k]
			if !exists {
				return false
			}
			if !compareStructures(actV, expV) {
				return false
			}
		}
		return true
	}

	// If expected is an array
	expectedArr, isExpectedArr := expected.([]interface{})
	if isExpectedArr {
		actualArr, isActualArr := actual.([]interface{})
		if !isActualArr {
			return false
		}
		// Require array lengths to match? Or just elements to match?
		// For schema validation, let's require lengths matching for strictness
		if len(actualArr) != len(expectedArr) {
			return false
		}
		for i, expV := range expectedArr {
			if !compareStructures(actualArr[i], expV) {
				return false
			}
		}
		return true
	}

	// Primitive comparison
	// For schema validation, we compare the type of the value
	if expected == nil {
		return actual == nil
	}

	// Compare types of primitives
	switch expected.(type) {
	case string:
		_, ok := actual.(string)
		return ok
	case float64:
		_, ok := actual.(float64)
		return ok
	case bool:
		_, ok := actual.(bool)
		return ok
	}

	return false
}

// getNestedValue extracts a string value from nested JSON using dot notation
func getNestedValue(data map[string]interface{}, key string) string {
	val, _ := getNestedValueEx(data, key)
	return interfaceToString(val)
}

// getNestedValueEx extracts the raw interface value and a boolean indicating if it exists
func getNestedValueEx(data map[string]interface{}, key string) (interface{}, bool) {
	if key == "" {
		return data, true // root object
	}
	parts := strings.Split(key, ".")
	var current interface{} = data

	for i, part := range parts {
		// Try to navigate the object
		switch v := current.(type) {
		case map[string]interface{}:
			val, exists := v[part]
			if !exists {
				return nil, false // key completely missing
			}
			current = val
		default:
			return nil, false // Can't navigate further
		}

		if current == nil && i < len(parts)-1 {
			return nil, false // Intermediate object is null
		}
	}

	return current, true

}

// createMockResponse builds an HTTP response from a mock response
func createMockResponse(mockResp database.MockResponse) (*http.Response, error) {
	// Parse headers first to check for Content-Encoding
	var headers map[string]string
	if err := json.Unmarshal([]byte(mockResp.Headers), &headers); err != nil {
		fmt.Println("Error unmarshalling headers:", err)
		headers = make(map[string]string)
	}

	// Check for Content-Encoding header
	contentEncoding := ""
	for key, value := range headers {
		if strings.ToLower(key) == "content-encoding" {
			contentEncoding = strings.ToLower(value)
			break
		}
	}

	// Prepare response body based on Content-Encoding
	var body io.ReadCloser
	var contentLength int64

	switch contentEncoding {
	case "gzip":
		// Compress the body using gzip
		var buf bytes.Buffer
		writer := gzip.NewWriter(&buf)
		if _, err := writer.Write([]byte(mockResp.Body)); err != nil {
			writer.Close()
			return nil, fmt.Errorf("failed to gzip compress response body: %w", err)
		}
		if err := writer.Close(); err != nil {
			return nil, fmt.Errorf("failed to close gzip writer: %w", err)
		}
		body = io.NopCloser(&buf)
		contentLength = int64(buf.Len())

	case "br":
		// Compress the body using Brotli
		var buf bytes.Buffer
		writer := brotli.NewWriter(&buf)
		if _, err := writer.Write([]byte(mockResp.Body)); err != nil {
			writer.Close()
			return nil, fmt.Errorf("failed to brotli compress response body: %w", err)
		}
		if err := writer.Close(); err != nil {
			return nil, fmt.Errorf("failed to close brotli writer: %w", err)
		}
		body = io.NopCloser(&buf)
		contentLength = int64(buf.Len())

	default:
		// No compression or unsupported encoding, use raw body
		body = io.NopCloser(strings.NewReader(mockResp.Body))
		contentLength = int64(len(mockResp.Body))
	}

	// Create response
	resp := &http.Response{
		StatusCode:    mockResp.StatusCode,
		Body:          body,
		Header:        make(http.Header),
		ContentLength: contentLength,
	}

	// Set headers
	for key, value := range headers {
		resp.Header.Set(key, value)
	}

	return resp, nil
}

// createErrorResponse creates a standard error response
// trimAliasSegment drops a leading "/<alias>" only when it is a whole path
// segment, so alias "app" leaves "/application/x" untouched.
func trimAliasSegment(path, alias string) string {
	prefix := "/" + alias
	if path == prefix || strings.HasPrefix(path, prefix+"/") {
		return path[len(prefix):]
	}
	return path
}

func createErrorResponse(statusCode int, message string) *http.Response {
	respBody := map[string]interface{}{
		"error":   true,
		"message": message,
	}

	jsonBody, _ := json.Marshal(respBody)
	body := io.NopCloser(bytes.NewBuffer(jsonBody))

	resp := &http.Response{
		StatusCode:    statusCode,
		Body:          body,
		Header:        make(http.Header),
		ContentLength: int64(len(jsonBody)),
	}

	resp.Header.Set("Content-Type", "application/json")
	return resp
}

// createDefaultJSONResponse creates a default JSON response with 200 status code
func createDefaultJSONResponse(message string) *http.Response {
	responseBody := map[string]interface{}{
		"message": message,
	}

	jsonBody, _ := json.Marshal(responseBody)
	jsonString := string(jsonBody)

	body := io.NopCloser(strings.NewReader(jsonString))

	resp := &http.Response{
		StatusCode:    http.StatusOK,
		Body:          body,
		Header:        make(http.Header),
		ContentLength: int64(len(jsonString)),
	}

	resp.Header.Set("Content-Type", "application/json; charset=utf-8")
	return resp
}

// applyDelay applies delay based on priority: Response DelayMS > Endpoint DelayMs > Project DelayMs
// Response parameter is optional - pass nil when response delay is not applicable
func (s *MockService) applyDelay(project *database.Project, endpoint *database.MockEndpoint, response *database.MockResponse) {
	var delayMs int

	// Response delay has highest priority
	if response != nil {
		if response.DelayMS > 0 {
			delayMs = response.DelayMS
		}
	}

	// Endpoint delay overrides project delay
	if endpoint != nil && delayMs == 0 {
		if endpoint.AdvanceConfig != "" {
			if endpointConfig, err := database.ParseEndpointAdvanceConfig(endpoint.AdvanceConfig); err == nil && endpointConfig.DelayMs > 0 {
				delayMs = endpointConfig.DelayMs
			}
		}
	}

	// Get project-level delay from advance config
	if project != nil && delayMs == 0 {
		if project.AdvanceConfig != "" {
			if projectConfig, err := database.ParseProjectAdvanceConfig(project.AdvanceConfig); err == nil {
				delayMs = projectConfig.DelayMs
			}
		}
	}

	// Apply delay if configured
	if delayMs > 0 {
		time.Sleep(time.Duration(delayMs) * time.Millisecond)
	}
}
