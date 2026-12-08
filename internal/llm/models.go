package llm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
)

// ModelInfo is what a provider's GET /models says about the configured
// model.
type ModelInfo struct {
	Listed      bool   // the model (or an alias of it) is in the list
	Deprecation string // retirement date the provider announced (Mistral "deprecation"), if any
	Replacement string // the model it suggests instead, if any
}

// ErrNoModelList: the provider has no usable GET /models (not every
// OpenAI-compatible server implements it); nothing can be concluded.
var ErrNoModelList = errors.New("provider has no model list")

// CheckModel asks the provider's GET {base_url}/models whether the
// configured model is still offered. Ids are compared with and without a
// "models/" prefix (Gemini), and Mistral's aliases are honoured. Not every
// served model is listed (Mistral still answers some legacy ids it no
// longer lists), so "not listed" only means it may have been retired.
func (p *Provider) CheckModel(ctx context.Context) (ModelInfo, error) {
	return p.CheckModelWith(ctx, p.http)
}

// CheckModelWith is CheckModel sending the request with hc (fedisum doctor
// passes a netguard client). It only lists models; nothing is generated.
func (p *Provider) CheckModelWith(ctx context.Context, hc *http.Client) (ModelInfo, error) {
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimSuffix(p.cfg.BaseURL, "/")+"/models", nil)
	if err != nil {
		return ModelInfo{}, err
	}
	if p.apiKey != "" {
		req.Header.Set("Authorization", "Bearer "+p.apiKey)
	}
	res, err := hc.Do(req)
	if err != nil {
		return ModelInfo{}, err
	}
	defer res.Body.Close()
	data, _ := io.ReadAll(io.LimitReader(res.Body, 8<<20))
	if res.StatusCode/100 != 2 {
		return ModelInfo{}, fmt.Errorf("%w (http %d)", ErrNoModelList, res.StatusCode)
	}
	var out struct {
		Data []struct {
			ID          string   `json:"id"`
			Aliases     []string `json:"aliases"`
			Deprecation *string  `json:"deprecation"`
			Replacement *string  `json:"deprecation_replacement_model"`
		} `json:"data"`
	}
	if err := json.Unmarshal(data, &out); err != nil || len(out.Data) == 0 {
		return ModelInfo{}, ErrNoModelList
	}
	want := strings.TrimPrefix(p.cfg.Model, "models/")
	for _, m := range out.Data {
		ids := append([]string{m.ID}, m.Aliases...)
		for _, id := range ids {
			if strings.TrimPrefix(id, "models/") != want {
				continue
			}
			mi := ModelInfo{Listed: true}
			if m.Deprecation != nil {
				mi.Deprecation = *m.Deprecation
			}
			if m.Replacement != nil {
				mi.Replacement = *m.Replacement
			}
			return mi, nil
		}
	}
	return ModelInfo{}, nil
}

// CheckModels runs CheckModel for every provider and logs a warning for a
// model that is announced for retirement or no longer listed. A provider
// without a model list is logged at debug level only.
func (c *Chain) CheckModels(ctx context.Context, log *slog.Logger) {
	for _, p := range c.Providers {
		mi, err := p.CheckModel(ctx)
		switch {
		case err != nil:
			log.Debug("llm model check skipped", "provider", p.cfg.Name, "err", err)
		case !mi.Listed:
			log.Warn("llm model not in the provider's model list: it may have been renamed or retired (update \"model\" if requests start failing)",
				"provider", p.cfg.Name, "model", p.cfg.Model)
		case mi.Deprecation != "":
			args := []any{"provider", p.cfg.Name, "model", p.cfg.Model, "retires", mi.Deprecation}
			if mi.Replacement != "" {
				args = append(args, "replacement", mi.Replacement)
			}
			log.Warn("llm model is scheduled for retirement", args...)
		}
	}
}
