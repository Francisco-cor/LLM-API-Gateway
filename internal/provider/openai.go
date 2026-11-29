package provider

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// OpenAI implements Provider for the OpenAI Chat Completions wire format.
// Since the gateway's unified format is already OpenAI-compatible, requests
// and responses are forwarded verbatim.
//
// The same type backs both the native OpenAI adapter and every configured
// OpenAI-compatible endpoint: NewOpenAI wires the historical defaults, while
// NewOpenAICompatible accepts the operator's endpoint configuration.
type OpenAI struct {
	name         string
	apiKey       string
	base         *url.URL
	baseErr      error
	models       []string
	client       *http.Client
	streamClient *http.Client
	streamIdle   time.Duration
	authType     string
	authHeader   string
	authScheme   string
	headers      map[string]string
	query        map[string]string
	chatPath     string
	embedPath    string
	modelsPath   string
	healthPath   string
	discover     bool
}

// OpenAICompatible is an alias for the configurable adapter. The concrete type
// stays OpenAI so existing callers and type assertions keep working.
type OpenAICompatible = OpenAI

// OpenAICompatibleOptions describes an OpenAI-compatible upstream. Empty auth
// type defaults to bearer; empty auth header defaults to Authorization; empty
// bearer scheme defaults to Bearer. Empty paths disable that endpoint.
type OpenAICompatibleOptions struct {
	Name           string
	APIKey         string
	BaseURL        string
	Timeout        time.Duration
	Models         []string
	AuthType       string
	AuthHeader     string
	AuthScheme     string
	Headers        map[string]string
	Query          map[string]string
	ChatPath       string
	EmbeddingsPath string
	ModelsPath     string
	HealthPath     string
	Discover       bool
	// AllowPrivate and StreamIdleTimeout harden the upstream transport; see
	// HTTPOptions.
	AllowPrivate      bool
	StreamIdleTimeout time.Duration
}

func NewOpenAI(apiKey, baseURL string, timeout time.Duration, models []string) *OpenAI {
	return NewOpenAICompatible(OpenAICompatibleOptions{
		Name:           "openai",
		APIKey:         apiKey,
		BaseURL:        baseURL,
		Timeout:        timeout,
		Models:         models,
		AuthType:       "bearer",
		AuthHeader:     "Authorization",
		AuthScheme:     "Bearer",
		ChatPath:       "/chat/completions",
		EmbeddingsPath: "/embeddings",
		ModelsPath:     "/models",
		HealthPath:     "/models",
		Discover:       true,
	})
}

func NewOpenAICompatible(opts OpenAICompatibleOptions) *OpenAI {
	base, baseErr := parseOpenAIBaseURL(opts.BaseURL)
	httpOpts := HTTPOptions{AllowPrivate: opts.AllowPrivate, StreamIdleTimeout: opts.StreamIdleTimeout}
	o := &OpenAI{
		name:         opts.Name,
		apiKey:       opts.APIKey,
		base:         base,
		baseErr:      baseErr,
		models:       opts.Models,
		client:       newHTTPClient(opts.Timeout, httpOpts),
		streamClient: newStreamHTTPClient(httpOpts),
		streamIdle:   httpOpts.streamIdle(),
		headers:      cloneStringMap(opts.Headers),
		query:        cloneStringMap(opts.Query),
		chatPath:     opts.ChatPath,
		embedPath:    opts.EmbeddingsPath,
		modelsPath:   opts.ModelsPath,
		healthPath:   opts.HealthPath,
		discover:     opts.Discover,
	}
	if baseErr != nil {
		return o
	}
	if err := o.configureAuth(opts); err != nil {
		o.baseErr = err
		return o
	}
	if err := validateProviderHeaders(o.headers); err != nil {
		o.baseErr = err
		return o
	}
	for _, path := range []struct{ field, value string }{
		{"chat", o.chatPath},
		{"embeddings", o.embedPath},
		{"models", o.modelsPath},
		{"health", o.healthPath},
	} {
		if err := validateOpenAICompatiblePath(opts.Name, path.field, path.value); err != nil {
			o.baseErr = err
			return o
		}
	}
	return o
}

func (o *OpenAI) Name() string { return o.name }

func (o *OpenAI) Models() []string { return o.models }

func (o *OpenAI) SetModels(models []string) { o.models = models }

// SupportsEncodingFormat reports that this adapter forwards the embeddings body
// verbatim, so the upstream understands encoding_format.
func (o *OpenAI) SupportsEncodingFormat(string) bool { return true }

func (o *OpenAI) Send(ctx context.Context, req ChatRequest) (ChatResponse, error) {
	if o.baseErr != nil {
		return ChatResponse{}, o.baseErr
	}
	body, err := marshalJSON(req)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("marshal request: %w", err)
	}

	httpReq, err := o.newRequest(ctx, http.MethodPost, o.chatPath, req.Model, "chat", body, "")
	if err != nil {
		return ChatResponse{}, fmt.Errorf("build request: %w", err)
	}

	resp, err := o.client.Do(httpReq)
	if err != nil {
		return ChatResponse{}, newTransportError(o.Name(), err)
	}
	defer resp.Body.Close()

	data, err := readProviderResponse(resp.Body)
	if err != nil {
		return ChatResponse{}, fmt.Errorf("read response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		return ChatResponse{}, &ProviderError{
			ProviderName: o.Name(),
			StatusCode:   resp.StatusCode,
			Message:      providerErrorMessage(data),
			Retryable:    resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500,
			RetryAfter:   parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}

	var result ChatResponse
	if err := json.Unmarshal(data, &result); err != nil {
		return ChatResponse{}, fmt.Errorf("parse response: %w", err)
	}
	return result, nil
}

func (o *OpenAI) SendStream(ctx context.Context, req ChatRequest) (<-chan StreamChunk, <-chan error) {
	ch := make(chan StreamChunk, 16)
	errCh := make(chan error, 1)

	go func() {
		defer close(ch)
		defer close(errCh)

		if o.baseErr != nil {
			errCh <- o.baseErr
			return
		}
		req.Stream = true
		body, err := marshalJSON(req)
		if err != nil {
			errCh <- fmt.Errorf("marshal request: %w", err)
			return
		}
		httpReq, err := o.newRequest(ctx, http.MethodPost, o.chatPath, req.Model, "chat", body, "text/event-stream")
		if err != nil {
			errCh <- fmt.Errorf("build request: %w", err)
			return
		}

		resp, err := o.streamClient.Do(httpReq)
		if err != nil {
			errCh <- newTransportError(o.Name(), err)
			return
		}
		defer resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			data, _ := readProviderResponse(resp.Body)
			errCh <- &ProviderError{
				ProviderName: o.Name(),
				StatusCode:   resp.StatusCode,
				Message:      providerErrorMessage(data),
				Retryable:    resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500,
				RetryAfter:   parseRetryAfter(resp.Header.Get("Retry-After")),
			}
			return
		}

		streamBody := newStreamBody(resp.Body, o.streamIdle)
		defer streamBody.Close()
		reader := newSSEReader(streamBody)
		sawDone := false
		for {
			event, err := reader.Next()
			if err != nil {
				if ctx.Err() != nil {
					errCh <- ctx.Err()
					return
				}
				if errors.Is(err, io.EOF) {
					break
				}
				if errors.Is(err, errSSEEventTooLarge) {
					errCh <- sseEventTooLargeError(o.Name())
					return
				}
				errCh <- &ProviderError{ProviderName: o.Name(), Message: err.Error(), Retryable: false}
				return
			}
			payload := strings.TrimSpace(event.Data)
			if payload == "" {
				continue
			}
			if payload == "[DONE]" {
				sawDone = true
				break
			}
			if providerErr := providerStreamError(o.Name(), []byte(payload)); providerErr != nil {
				errCh <- providerErr
				return
			}
			var chunk StreamChunk
			if err := json.Unmarshal([]byte(payload), &chunk); err != nil {
				errCh <- &ProviderError{
					ProviderName: o.Name(),
					Message:      "invalid upstream stream chunk: " + err.Error(),
					Retryable:    false,
				}
				return
			}
			if chunk.Choices == nil {
				chunk.Choices = []StreamChoice{}
			}
			select {
			case ch <- chunk:
			case <-ctx.Done():
				errCh <- ctx.Err()
				return
			}
		}
		if !sawDone {
			errCh <- streamTruncatedError(o.Name())
		}
	}()

	return ch, errCh
}

// HealthCheck probes HealthPath when configured. An empty health path means
// the operator disabled probing, so it succeeds without an upstream request.
func (o *OpenAI) HealthCheck(ctx context.Context) error {
	if o.baseErr != nil {
		return o.baseErr
	}
	if o.healthPath == "" {
		return nil
	}
	httpReq, err := o.newRequest(ctx, http.MethodGet, o.healthPath, "", "health", nil, "")
	if err != nil {
		return err
	}

	resp, err := o.client.Do(httpReq)
	if err != nil {
		return err
	}
	defer resp.Body.Close()

	_, readErr := readProviderResponse(resp.Body)
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	if readErr != nil {
		return fmt.Errorf("read response: %w", readErr)
	}
	return nil
}

func (o *OpenAI) Embed(ctx context.Context, req EmbeddingRequest) (EmbeddingResponse, error) {
	if o.baseErr != nil {
		return EmbeddingResponse{}, o.baseErr
	}
	body, err := marshalJSON(req)
	if err != nil {
		return EmbeddingResponse{}, fmt.Errorf("marshal request: %w", err)
	}
	httpReq, err := o.newRequest(ctx, http.MethodPost, o.embedPath, req.Model, "embeddings", body, "")
	if err != nil {
		return EmbeddingResponse{}, fmt.Errorf("build request: %w", err)
	}
	resp, err := o.client.Do(httpReq)
	if err != nil {
		return EmbeddingResponse{}, newTransportError(o.Name(), err)
	}
	defer resp.Body.Close()
	data, err := readProviderResponse(resp.Body)
	if err != nil {
		return EmbeddingResponse{}, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return EmbeddingResponse{}, &ProviderError{
			ProviderName: o.Name(),
			StatusCode:   resp.StatusCode,
			Message:      providerErrorMessage(data),
			Retryable:    resp.StatusCode == http.StatusTooManyRequests || resp.StatusCode >= 500,
			RetryAfter:   parseRetryAfter(resp.Header.Get("Retry-After")),
		}
	}
	var result EmbeddingResponse
	if err := json.Unmarshal(data, &result); err != nil {
		return EmbeddingResponse{}, fmt.Errorf("parse response: %w", err)
	}
	return result, nil
}

// DiscoverModels fetches the model list from ModelsPath. An empty models path
// disables discovery; callers decide whether and when to call this method.
func (o *OpenAI) DiscoverModels(ctx context.Context) ([]string, error) {
	if o.baseErr != nil {
		return nil, o.baseErr
	}
	if o.modelsPath == "" {
		return nil, fmt.Errorf("provider %s: model discovery is disabled: no models path configured", o.Name())
	}
	httpReq, err := o.newRequest(ctx, http.MethodGet, o.modelsPath, "", "models", nil, "")
	if err != nil {
		return nil, err
	}
	resp, err := o.client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	data, err := readProviderResponse(resp.Body)
	if err != nil {
		return nil, fmt.Errorf("read response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	var body struct {
		Data []struct {
			ID string `json:"id"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &body); err != nil {
		return nil, err
	}
	var models []string
	for _, m := range body.Data {
		models = append(models, m.ID)
	}
	return models, nil
}

func (o *OpenAI) configureAuth(opts OpenAICompatibleOptions) error {
	authType := strings.ToLower(strings.TrimSpace(opts.AuthType))
	if authType == "" {
		authType = "bearer"
	}
	switch authType {
	case "bearer":
		header, scheme, err := o.authConfig("bearer", opts.AuthHeader, opts.AuthScheme)
		if err != nil {
			return err
		}
		o.authType = "bearer"
		o.authHeader = header
		o.authScheme = scheme
	case "header":
		header, _, err := o.authConfig("header", opts.AuthHeader, "")
		if err != nil {
			return err
		}
		o.authType = "header"
		o.authHeader = header
	case "none":
		o.authType = "none"
	default:
		return fmt.Errorf("unsupported auth type %q: must be bearer, header or none", opts.AuthType)
	}
	return nil
}

func (o *OpenAI) authConfig(authType, header, scheme string) (string, string, error) {
	if header == "" {
		header = "Authorization"
	}
	if !validHeaderName(header) || strings.ContainsAny(header, "\r\n") {
		return "", "", fmt.Errorf("invalid auth header name %q", header)
	}
	header = http.CanonicalHeaderKey(header)
	if authType != "bearer" {
		return header, "", nil
	}
	scheme = strings.TrimSpace(scheme)
	if scheme == "" {
		scheme = "Bearer"
	}
	if strings.ContainsAny(scheme, "\r\n") {
		return "", "", fmt.Errorf("invalid auth scheme %q: must not contain CR/LF", scheme)
	}
	return header, scheme, nil
}

func (o *OpenAI) applyAuth(req *http.Request) {
	switch o.authType {
	case "bearer":
		req.Header.Set(o.authHeader, o.authScheme+" "+o.apiKey)
	case "header":
		req.Header.Set(o.authHeader, o.apiKey)
	}
}

func (o *OpenAI) newRequest(ctx context.Context, method, path, model, kind string, body []byte, accept string) (*http.Request, error) {
	endpoint, err := o.endpointURL(path, model, kind)
	if err != nil {
		return nil, err
	}
	var reader io.Reader
	if body != nil {
		reader = bytes.NewReader(body)
	}
	httpReq, err := http.NewRequestWithContext(ctx, method, endpoint, reader)
	if err != nil {
		return nil, err
	}
	if body != nil {
		httpReq.Header.Set("Content-Type", "application/json")
	}
	if accept != "" {
		httpReq.Header.Set("Accept", accept)
	}
	for header, value := range o.headers {
		httpReq.Header.Set(header, value)
	}
	o.applyAuth(httpReq)
	return httpReq, nil
}

// endpointURL joins the configured base path and endpoint template, expands
// {model} as a single escaped path segment, and merges fixed query parameters.
// The query is always built through net/url; it is never concatenated into a
// path.
func (o *OpenAI) endpointURL(pathTemplate, model, kind string) (string, error) {
	if o.baseErr != nil {
		return "", o.baseErr
	}
	if pathTemplate == "" {
		return "", fmt.Errorf("provider %s: %s path is not configured", o.name, kind)
	}
	base := *o.base
	rawPath := strings.TrimRight(base.EscapedPath(), "/") + escapePathTemplate(pathTemplate, model)
	decodedPath, err := url.PathUnescape(rawPath)
	if err != nil {
		return "", fmt.Errorf("build %s URL: %w", kind, err)
	}
	base.Path = decodedPath
	base.RawPath = rawPath
	base.Fragment = ""
	base.RawFragment = ""

	query := base.Query()
	for key, value := range o.query {
		query.Set(key, value)
	}
	base.RawQuery = query.Encode()
	return base.String(), nil
}

func escapePathTemplate(template, model string) string {
	escapedModel := url.PathEscape(model)
	segments := strings.Split(template, "/")
	for i, segment := range segments {
		if segment == "" {
			continue
		}
		if !strings.Contains(segment, "{model}") {
			segments[i] = url.PathEscape(segment)
			continue
		}
		parts := strings.Split(segment, "{model}")
		for j := range parts {
			parts[j] = url.PathEscape(parts[j])
		}
		segments[i] = strings.Join(parts, escapedModel)
	}
	return strings.Join(segments, "/")
}

func parseOpenAIBaseURL(raw string) (*url.URL, error) {
	normalized, err := normalizeBaseURL(raw)
	if err != nil {
		return nil, err
	}
	parsed, err := url.Parse(normalized)
	if err != nil {
		return nil, fmt.Errorf("invalid base URL %q: %w", raw, err)
	}
	return parsed, nil
}

func validateOpenAICompatiblePath(name, field, path string) error {
	if path == "" {
		return nil
	}
	if !strings.HasPrefix(path, "/") {
		return fmt.Errorf("provider %s: %s path %q must begin with /", name, field, path)
	}
	if strings.ContainsAny(path, "\r\n") {
		return fmt.Errorf("provider %s: %s path must not contain CR/LF", name, field)
	}
	if strings.Contains(path, "://") {
		return fmt.Errorf("provider %s: %s path %q must be a path, not an absolute URL", name, field, path)
	}
	if strings.Contains(path, "..") {
		return fmt.Errorf("provider %s: %s path %q must not contain a parent path segment", name, field, path)
	}
	return nil
}

func validateProviderHeaders(headers map[string]string) error {
	for name, value := range headers {
		if !validHeaderName(name) || strings.ContainsAny(name, "\r\n") {
			return fmt.Errorf("invalid HTTP header name %q", name)
		}
		if strings.ContainsAny(value, "\r\n") {
			return fmt.Errorf("header %q must not contain CR/LF", name)
		}
	}
	return nil
}

// validHeaderName implements the RFC 7230 token rule for header field names.
func validHeaderName(name string) bool {
	if name == "" {
		return false
	}
	const punctuation = "!#$%&'*+-.^_`|~"
	for i := 0; i < len(name); i++ {
		c := name[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') {
			continue
		}
		if strings.ContainsRune(punctuation, rune(c)) {
			continue
		}
		return false
	}
	return true
}

func cloneStringMap(in map[string]string) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	for key, value := range in {
		out[key] = value
	}
	return out
}
