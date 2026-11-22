//go:build unit

package service

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Wei-Shaw/sub2api/internal/config"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"
	"github.com/tidwall/gjson"
)

func TestCompatibleImagesProviderModels(t *testing.T) {
	gin.SetMode(gin.TestMode)
	for _, model := range []string{"gemini-2.5-flash-image", "gemini-2.5-flash-image-preview", "gemini-3-pro-image", "gemini-3.1-flash-image", "nano-banana2", "nano-banana2-2k", "vendor/custom-image-v3", "future-model", "gpt-5.5"} {
		t.Run(model, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"model":%q,"prompt":"draw"}`, model))
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, openAIImagesGenerationsEndpoint, bytes.NewReader(body))
			parsed, err := (&OpenAIGatewayService{}).ParseOpenAIImagesRequest(c, body)
			require.NoError(t, err)
			require.True(t, (&Account{Platform: PlatformOpenAI, Type: AccountTypeAPIKey}).SupportsOpenAIImageCapability(parsed.RequiredCapability))
			for _, typ := range []string{AccountTypeOAuth, AccountTypeSetupToken} {
				require.False(t, (&Account{Platform: PlatformOpenAI, Type: typ}).SupportsOpenAIImageCapability(parsed.RequiredCapability))
			}
			require.False(t, isOpenAIImageGenerationModel(model), "compatible image IDs must not enter native Responses normalization")
		})
	}
	for _, model := range []string{"bad\nmodel", "bad\x00model", "bad\x7fmodel"} {
		t.Run("reject_"+model, func(t *testing.T) {
			body, err := json.Marshal(map[string]string{"model": model, "prompt": "draw"})
			require.NoError(t, err)
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, openAIImagesGenerationsEndpoint, bytes.NewReader(body))
			_, err = (&OpenAIGatewayService{}).ParseOpenAIImagesRequest(c, body)
			require.ErrorContains(t, err, "invalid image model")
		})
	}
}

func TestCompatibleImagesModelValidation(t *testing.T) {
	for _, value := range []string{`123`, `true`, `[]`, `{}`} {
		t.Run(value, func(t *testing.T) {
			body := []byte(fmt.Sprintf(`{"model":%s,"prompt":"draw"}`, value))
			c, _ := gin.CreateTestContext(httptest.NewRecorder())
			c.Request = httptest.NewRequest(http.MethodPost, openAIImagesGenerationsEndpoint, bytes.NewReader(body))
			_, err := (&OpenAIGatewayService{}).ParseOpenAIImagesRequest(c, body)
			require.ErrorContains(t, err, "invalid model field type")
		})
	}
	for _, model := range []string{"", "  ", "bad\nmodel", "bad\x00model"} {
		require.Error(t, validateCompatibleImagesModel(model))
	}
}

func TestCompatibleImagesChannelMappingCannotRemoveAPIKeyFence(t *testing.T) {
	for _, original := range []string{"gpt-image-2", "nano-banana2"} {
		req := &OpenAIImagesRequest{Model: original, ExplicitModel: true}
		req.RequiredCapability = classifyOpenAIImagesCapability(req)
		for _, mapped := range []string{"", "gpt-image-2", "nano-banana2", "vendor/new-model"} {
			capability := req.RequiredCapabilityForModel(mapped)
			if original == "nano-banana2" || (mapped != "" && mapped != "gpt-image-2") {
				require.Equal(t, OpenAIImagesCapabilityAPIKey, capability)
			} else {
				require.Equal(t, OpenAIImagesCapabilityNative, capability)
			}
		}
	}
}

func TestCompatibleImagesForwardProviders(t *testing.T) {
	for _, model := range []string{"gemini-3.1-flash-image", "nano-banana2", "nano-banana2-2k", "vendor/custom-image-v3"} {
		t.Run(model, func(t *testing.T) {
			gin.SetMode(gin.TestMode)
			for _, kind := range []string{"generation", "json_edit", "multipart_edit", "composite_multipart_alias", "channel_mapping", "account_mapping"} {
				t.Run(kind, func(t *testing.T) {
					endpoint := openAIImagesGenerationsEndpoint
					contentType := "application/json"
					channelModel := ""
					credentials := map[string]any{"api_key": "image-key", "base_url": "https://compatible.example/v1"}
					requestModel := model
					if kind == "channel_mapping" {
						requestModel, channelModel = "gpt-image-2", model
					}
					if kind == "account_mapping" {
						requestModel = "gpt-image-2"
						credentials["model_mapping"] = map[string]any{requestModel: model}
					}
					body := []byte(fmt.Sprintf(`{"model":%q,"prompt":"draw","size":"1024x1024","custom_field":"preserved"}`, requestModel))
					if kind == "json_edit" {
						endpoint = openAIImagesEditsEndpoint
						body = []byte(fmt.Sprintf(`{"model":%q,"prompt":"draw","images":[{"image_url":"https://source.example/input.png"}],"custom_field":"preserved"}`, model))
					}
					if strings.Contains(kind, "multipart") {
						endpoint = openAIImagesEditsEndpoint
						if kind == "composite_multipart_alias" {
							requestModel = "public-image"
						}
						var buf bytes.Buffer
						writer := multipart.NewWriter(&buf)
						require.NoError(t, writer.WriteField("model", requestModel))
						require.NoError(t, writer.WriteField("prompt", "draw"))
						require.NoError(t, writer.WriteField("custom_field", "preserved"))
						part, err := writer.CreateFormFile("image", "input.png")
						require.NoError(t, err)
						_, err = part.Write([]byte("original-image-bytes"))
						require.NoError(t, err)
						require.NoError(t, writer.Close())
						body, contentType = buf.Bytes(), writer.FormDataContentType()
					}
					rec := httptest.NewRecorder()
					c, _ := gin.CreateTestContext(rec)
					c.Request = httptest.NewRequest(http.MethodPost, endpoint, bytes.NewReader(body))
					c.Request.Header.Set("Content-Type", contentType)
					if kind == "composite_multipart_alias" {
						ctx := WithResolvedTargetPlatform(c.Request.Context(), PlatformOpenAI)
						ctx = WithCompositeRouteDecision(ctx, CompositeRouteDecision{Matched: true, TargetPlatform: PlatformOpenAI, UpstreamModel: model, PublicModel: requestModel})
						c.Request = c.Request.WithContext(ctx)
					}
					upstream := &httpUpstreamRecorder{resp: &http.Response{StatusCode: 200, Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(strings.NewReader(`{"data":[{"b64_json":"aW1hZ2U="}]}`))}}
					svc := &OpenAIGatewayService{cfg: &config.Config{}, httpUpstream: upstream}
					parsed, err := svc.ParseOpenAIImagesRequest(c, body)
					require.NoError(t, err)
					if kind == "channel_mapping" {
						require.Equal(t, OpenAIImagesCapabilityAPIKey, parsed.RequiredCapabilityForModel(channelModel))
					}
					result, err := svc.ForwardImages(c.Request.Context(), c, &Account{ID: 1, Platform: PlatformOpenAI, Type: AccountTypeAPIKey, Credentials: credentials}, body, parsed, channelModel)
					require.NoError(t, err)
					require.Equal(t, 1, result.ImageCount)
					require.Equal(t, model, result.UpstreamModel)
					require.Equal(t, firstNonEmptyString(channelModel, parsed.Model), result.Model)
					require.Equal(t, "https://compatible.example"+endpoint, upstream.lastReq.URL.String())
					require.Equal(t, "Bearer image-key", upstream.lastReq.Header.Get("Authorization"))
					if strings.Contains(kind, "multipart") {
						r := httptest.NewRequest(http.MethodPost, endpoint, bytes.NewReader(upstream.lastBody))
						r.Header.Set("Content-Type", upstream.lastReq.Header.Get("Content-Type"))
						require.NoError(t, r.ParseMultipartForm(1<<20))
						require.Equal(t, model, r.FormValue("model"))
						require.Equal(t, "preserved", r.FormValue("custom_field"))
						file, _, err := r.FormFile("image")
						require.NoError(t, err)
						defer file.Close()
						data, err := io.ReadAll(file)
						require.NoError(t, err)
						require.Equal(t, "original-image-bytes", string(data))
					} else {
						require.Equal(t, model, gjson.GetBytes(upstream.lastBody, "model").String())
						require.Equal(t, "preserved", gjson.GetBytes(upstream.lastBody, "custom_field").String())
					}
				})
			}
		})
	}
}

func TestCompatibleImagesNativeAccountsRejectProvidersBeforeForwarding(t *testing.T) {
	for _, providerModel := range []string{"gemini-3-pro-image", "nano-banana2", "vendor/custom-v4"} {
		t.Run(providerModel, func(t *testing.T) {
			for _, typ := range []string{AccountTypeOAuth, AccountTypeSetupToken} {
				for _, mapping := range []bool{false, true} {
					t.Run(fmt.Sprintf("%s/mapping=%t", typ, mapping), func(t *testing.T) {
						model := providerModel
						account := &Account{Platform: PlatformOpenAI, Type: typ, Credentials: map[string]any{"access_token": "unused"}}
						if mapping {
							account.Credentials["model_mapping"] = map[string]any{"gpt-image-2": model}
							model = "gpt-image-2"
						}
						c, _ := gin.CreateTestContext(httptest.NewRecorder())
						c.Request = httptest.NewRequest(http.MethodPost, openAIImagesGenerationsEndpoint, nil)
						upstream := &httpUpstreamRecorder{}
						svc := &OpenAIGatewayService{httpUpstream: upstream}
						_, err := svc.ForwardImages(context.Background(), c, account, nil, &OpenAIImagesRequest{Model: model}, "")
						require.ErrorContains(t, err, "images endpoint requires an image model")
						require.Empty(t, upstream.requests)
					})
				}
			}
		})
	}
}
