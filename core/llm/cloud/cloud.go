// Package cloud reaches models on a company's own cloud account, with the
// identity of the machine or a federated token instead of API keys.
package cloud

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/anthropics/anthropic-sdk-go/v2"
	"github.com/anthropics/anthropic-sdk-go/v2/bedrock"
	"github.com/anthropics/anthropic-sdk-go/v2/lib/betafallback"
	"github.com/anthropics/anthropic-sdk-go/v2/option"
	"github.com/anthropics/anthropic-sdk-go/v2/vertex"
	"github.com/aws/aws-sdk-go-v2/aws"
	"github.com/aws/aws-sdk-go-v2/config"
	"github.com/aws/aws-sdk-go-v2/credentials/stscreds"
	"github.com/aws/aws-sdk-go-v2/service/sts"

	"github.com/ddecaro11/botless/core/llm"
)

// fallback answers when safety filters decline a request. The option must
// come before the platform's one.
func fallback(model string) option.RequestOption {
	return option.WithMiddleware(betafallback.BetaRefusalFallbackMiddleware([]anthropic.BetaFallbackParam{{Model: anthropic.Model(model)}}))
}

// Bedrock uses the AWS default credential chain: instance or pod role, SSO, or
// AWS_ROLE_ARN with AWS_WEB_IDENTITY_TOKEN_FILE. With a role, that identity
// assumes it: this is how a company grants access without handing out keys.
func Bedrock(ctx context.Context, model, region, role, externalID string) (*llm.Claude, error) {
	if model == "" {
		model = "global.anthropic.claude-opus-5-6"
	}
	var opts []func(*config.LoadOptions) error
	if region != "" {
		opts = append(opts, config.WithRegion(region))
	}
	cfg, err := config.LoadDefaultConfig(ctx, opts...)
	if err != nil {
		return nil, err
	}
	if role != "" {
		cfg.Credentials = aws.NewCredentialsCache(stscreds.NewAssumeRoleProvider(sts.NewFromConfig(cfg), role, func(o *stscreds.AssumeRoleOptions) {
			o.RoleSessionName = "botless"
			if externalID != "" {
				o.ExternalID = &externalID
			}
		}))
	}
	prefix := model[:strings.LastIndex(model, ".")+1]
	return llm.NewClaude(model, false, fallback(prefix+"claude-opus-4-8"), bedrock.WithConfig(cfg)), nil
}

// Vertex uses Google's application default credentials, which include workload
// identity federation.
func Vertex(ctx context.Context, model, region, project string) *llm.Claude {
	if region == "" {
		region = "eu"
	}
	return llm.NewClaude(model, false, fallback("claude-opus-4-8"), vertex.WithGoogleAuth(ctx, region, project))
}

// Azure returns an Azure OpenAI deployment. With an empty key the identity
// comes from Entra workload identity (AZURE_TENANT_ID, AZURE_CLIENT_ID,
// AZURE_FEDERATED_TOKEN_FILE); tenant and client replace the first two.
func Azure(resource, deployment, key, tenant, client string) *llm.OpenAI {
	o := &llm.OpenAI{
		BaseURL: fmt.Sprintf("https://%s.openai.azure.com/openai/deployments/%s", resource, deployment),
		Model:   deployment, APIKey: key, AzureVersion: "2024-10-21",
	}
	if key == "" {
		o.Token = (&entra{tenant: tenant, client: client}).token
	}
	return o
}

type entra struct {
	tenant, client string

	mu      sync.Mutex
	value   string
	expires time.Time
}

func (e *entra) token(ctx context.Context) (string, error) {
	e.mu.Lock()
	defer e.mu.Unlock()
	if time.Until(e.expires) > 2*time.Minute {
		return e.value, nil
	}
	tenant, client, file := e.tenant, e.client, os.Getenv("AZURE_FEDERATED_TOKEN_FILE")
	if tenant == "" {
		tenant = os.Getenv("AZURE_TENANT_ID")
	}
	if client == "" {
		client = os.Getenv("AZURE_CLIENT_ID")
	}
	if tenant == "" || client == "" || file == "" {
		return "", errors.New("azure: set an API key or AZURE_TENANT_ID, AZURE_CLIENT_ID and AZURE_FEDERATED_TOKEN_FILE")
	}
	assertion, err := os.ReadFile(file)
	if err != nil {
		return "", err
	}
	form := url.Values{
		"grant_type": {"client_credentials"}, "client_id": {client}, "scope": {"https://cognitiveservices.azure.com/.default"},
		"client_assertion_type": {"urn:ietf:params:oauth:client-assertion-type:jwt-bearer"}, "client_assertion": {strings.TrimSpace(string(assertion))},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, "https://login.microsoftonline.com/"+url.PathEscape(tenant)+"/oauth2/v2.0/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := (&http.Client{Timeout: 30 * time.Second}).Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	var r struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
		Error       string `json:"error_description"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&r); err != nil {
		return "", err
	}
	if r.AccessToken == "" {
		return "", errors.New("azure: " + r.Error)
	}
	e.value, e.expires = r.AccessToken, time.Now().Add(time.Duration(r.ExpiresIn)*time.Second)
	return e.value, nil
}
