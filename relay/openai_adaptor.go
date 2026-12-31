package relay

import (
	"bufio"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/llm-proxy/channel"
	"github.com/llm-proxy/proxy"
)

type OpenAIAdaptor struct{}

func (a *OpenAIAdaptor) GetRequestURL(info *RelayInfo) (string, error) {
	baseURL := info.BaseURL
	if strings.HasSuffix(baseURL, "/v1") {
		return fmt.Sprintf("%s/chat/completions", baseURL), nil
	}
	return fmt.Sprintf("%s/v1/chat/completions", baseURL), nil
}

func (a *OpenAIAdaptor) SetupRequestHeader(req *http.Header, info *RelayInfo) error {
	req.Set("Content-Type", "application/json")
	req.Set("Authorization", "Bearer "+info.APIKey)
	for k, v := range info.CustomHeaders {
		req.Set(k, v)
	}
	return nil
}

func (a *OpenAIAdaptor) ConvertRequest(c *gin.Context, info *RelayInfo, requestBody []byte) (any, error) {
	// Keep the request as a generic map so upstream-specific or newer OpenAI
	// fields (response_format, stream_options, seed, penalties, ...) survive
	// passthrough instead of being dropped by a partial struct.
	var req map[string]any
	if err := json.Unmarshal(requestBody, &req); err != nil {
		return nil, err
	}
	model, _ := req["model"].(string)
	info.OriginModel = model
	info.UpstreamModel = channel.ResolveModelAlias(model)
	if model != "" && info.UpstreamModel != model {
		req["model"] = info.UpstreamModel
	}
	if info.ThinkingLevel != "" {
		if eff, _ := req["reasoning_effort"].(string); eff == "" {
			req["reasoning_effort"] = info.ThinkingLevel
		}
	}
	if stream, ok := req["stream"].(bool); ok && stream {
		info.IsStream = true
	}
	return req, nil
}

func (a *OpenAIAdaptor) DoRequest(c *gin.Context, info *RelayInfo, requestBody io.Reader) (any, error) {
	url, err := a.GetRequestURL(info)
	if err != nil {
		return nil, err
	}
	httpReq, err := newUpstreamRequest(c, "POST", url, requestBody)
	if err != nil {
		return nil, err
	}
	_ = a.SetupRequestHeader(&httpReq.Header, info)

	client := proxy.GetClientWithTimeout(getRequestTimeout())
	resp, err := client.Do(httpReq)
	if err != nil {
		return nil, err
	}
	return resp, nil
}

func (a *OpenAIAdaptor) DoResponse(c *gin.Context, resp *http.Response, info *RelayInfo) (any, error) {
	defer resp.Body.Close()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return nil, err
	}

	if info.IsStream {
		return string(body), nil
	}
	var result any
	if err := json.Unmarshal(body, &result); err != nil {
		// Non-JSON 2xx response: pass through raw bytes rather than dropping the body.
		return json.RawMessage(body), nil
	}
	return result, nil
}

// streamResponse forwards OpenAI-compatible SSE bytes incrementally so streaming
// requests are not buffered until the upstream connection closes.
func (a *OpenAIAdaptor) streamResponse(c *gin.Context, resp *http.Response, info *RelayInfo) error {
	defer resp.Body.Close()

	c.Header("Content-Type", "text/event-stream")
	c.Header("Cache-Control", "no-cache")
	c.Header("Connection", "keep-alive")
	c.Header("X-Accel-Buffering", "no")

	flusher, ok := c.Writer.(http.Flusher)
	if !ok {
		return fmt.Errorf("streaming not supported")
	}

	reader := bufio.NewReader(resp.Body)
	for {
		line, err := reader.ReadString('\n')
		if len(line) > 0 {
			if strings.HasPrefix(line, "data:") {
				data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
				if data != "" && data != "[DONE]" {
					var chunk map[string]any
					if json.Unmarshal([]byte(data), &chunk) == nil {
						if m, ok := chunk["model"].(string); ok && m != "" {
							info.UpstreamModel = m
						}
						if usage, ok := chunk["usage"].(map[string]any); ok {
							if pt, ok := usage["prompt_tokens"].(float64); ok {
								info.InputTokens = int(pt)
							}
							if ct, ok := usage["completion_tokens"].(float64); ok {
								info.OutputTokens = int(ct)
							}
						}
					}
					if !info.FirstTokenRecorded {
						info.FirstTokenTime = time.Now()
						info.FirstTokenRecorded = true
					}
				}
			}
			if _, werr := c.Writer.WriteString(line); werr != nil {
				return werr
			}
			flusher.Flush()
		}
		if err == io.EOF {
			break
		}
		if err != nil {
			return err
		}
	}
	if info.InputTokens == 0 {
		info.InputTokens = info.PreCountTokens
	}
	return nil
}

func (a *OpenAIAdaptor) GetModelList() []string {
	return []string{}
}

func (a *OpenAIAdaptor) GetChannelName() string {
	return "openai"
}
