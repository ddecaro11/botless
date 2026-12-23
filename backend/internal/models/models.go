// Package models builds the language model clients from configuration.
package models

import (
	"context"
	"errors"
	"fmt"
	"os"
	"strconv"

	"github.com/anthropics/anthropic-sdk-go/v2/option"

	"github.com/ddecaro11/botless/core/llm"
	"github.com/ddecaro11/botless/core/llm/cloud"
)

// Config of a provider.
type Config struct {
	Provider string `json:"provider"` // anthropic | openai | azure | bedrock | vertex | none
	Model    string `json:"model"`
	BaseURL  string `json:"base_url,omitempty"`
	Key      string `json:"-"`
	Region   string `json:"region,omitempty"`
	Project  string `json:"project,omitempty"`  // Google Cloud
	Resource string `json:"resource,omitempty"` // Azure OpenAI
	Context  int    `json:"context,omitempty"`
}

// FromEnv reads LLM_*.
func FromEnv() Config {
	n, _ := strconv.Atoi(os.Getenv("LLM_CONTEXT"))
	c := Config{Provider: os.Getenv("LLM_PROVIDER"), Model: os.Getenv("LLM_MODEL"), BaseURL: os.Getenv("LLM_BASE_URL"), Key: os.Getenv("LLM_API_KEY"),
		Region: os.Getenv("LLM_REGION"), Project: os.Getenv("LLM_PROJECT"), Resource: os.Getenv("LLM_RESOURCE"), Context: n}
	if c.Provider == "" {
		c.Provider = "none"
		if os.Getenv("ANTHROPIC_API_KEY") != "" {
			c.Provider = "anthropic"
		}
	}
	return c
}

// Build returns the client, or nil for "none".
func Build(ctx context.Context, c Config) (llm.Client, error) {
	switch c.Provider {
	case "", "none":
		return nil, nil
	case "anthropic":
		var opts []option.RequestOption
		if c.Key != "" {
			opts = append(opts, option.WithAPIKey(c.Key))
		}
		return llm.NewClaude(c.Model, true, opts...), nil
	case "bedrock":
		return cloud.Bedrock(ctx, c.Model, c.Region), nil
	case "vertex":
		if c.Project == "" {
			return nil, errors.New("vertex: manca il progetto")
		}
		return cloud.Vertex(ctx, c.Model, c.Region, c.Project), nil
	case "azure":
		if c.Resource == "" || c.Model == "" {
			return nil, errors.New("azure: servono risorsa e modello (deployment)")
		}
		return cloud.Azure(c.Resource, c.Model, c.Key), nil
	case "openai":
		if c.Model == "" {
			return nil, errors.New("openai: manca il modello")
		}
		if c.BaseURL == "" {
			c.BaseURL = "https://api.openai.com/v1"
		}
		return &llm.OpenAI{BaseURL: c.BaseURL, APIKey: c.Key, Model: c.Model, Context: c.Context}, nil
	}
	return nil, fmt.Errorf("fornitore sconosciuto: %q", c.Provider)
}
