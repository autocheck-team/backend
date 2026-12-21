package recommendation

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"time"

	"github.com/autocheck-team/backend/internal/llm"
)

// Local mode never attaches provider credentials or redirects user queries.
var localHTTP = &http.Client{
	Timeout:       15 * time.Second,
	Transport:     &http.Transport{IdleConnTimeout: time.Minute, MaxConnsPerHost: 8},
	CheckRedirect: func(_ *http.Request, _ []*http.Request) error { return http.ErrUseLastResponse },
}

func (s *Service) embed(ctx context.Context, texts []string, prefix string) ([][]float64, error) {
	if s.cfg.LocalE5URL == "" {
		return s.model.Embed(ctx, texts, llm.Options{})
	}
	inputs := make([]string, len(texts))
	for i, v := range texts {
		inputs[i] = prefix + v
	}
	data, err := json.Marshal(map[string]any{"inputs": inputs, "truncate": true, "normalize": true})
	if err != nil {
		return nil, fmt.Errorf("encode local embeddings: %w", err)
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.cfg.LocalE5URL, bytes.NewReader(data))
	if err != nil {
		return nil, errors.New("invalid embedding endpoint")
	}
	req.Header.Set("Content-Type", "application/json")
	res, err := localHTTP.Do(req)
	if err != nil {
		return nil, errors.New("local embedding request failed")
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("local embedding status %d", res.StatusCode)
	}
	var vectors [][]float64
	body, err := io.ReadAll(io.LimitReader(res.Body, 1<<20))
	if err != nil || json.Unmarshal(body, &vectors) != nil || len(vectors) != len(inputs) {
		return nil, errors.New("invalid local embedding response")
	}
	for _, v := range vectors {
		if len(v) != 384 || !validVector(v) {
			return nil, errors.New("invalid E5-small vector")
		}
	}
	return vectors, nil
}
