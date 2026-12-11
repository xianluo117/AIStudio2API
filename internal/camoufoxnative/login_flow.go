package camoufoxnative

import (
	"context"
	"encoding/json"
	"errors"
	"net/url"
	"strings"
	"time"
)

const flowProjectsURL = "https://flow.google.com/projects"

func finishFlowLogin(ctx context.Context, options LoginOptions, studio LoginResult, connect func(context.Context, LoginOptions, string) error) error {
	if studio.VerificationPending || studio.VerificationError != "" {
		return errors.New("AI Studio 尚未完成验证，未连接 Google Flow")
	}
	return connect(ctx, options, studio.Email)
}

// connectFlow 在原来的隔离标签页中打开 Flow，等待用户完成官网的登录操作。它不修改页面内容或验证流程。
func (session *loginSession) connectFlow(ctx context.Context, options LoginOptions, studioEmail string) error {
	flowCtx, cancel := context.WithTimeout(ctx, 5*time.Minute)
	defer cancel()
	options.View.setStatus(liveViewWaiting)
	if _, err := session.client.command(flowCtx, "browsingContext.navigate", map[string]any{
		"context": session.contextID,
		"url":     flowProjectsURL,
		"wait":    "none",
	}); err != nil && !commandErrorContains(err, "NS_ERROR_ABORT") {
		return errors.New("无法打开 Google Flow 登录页")
	}
	for {
		pageURL, err := session.client.evaluateString(flowCtx, session.contextID, "location.href")
		if err == nil && isFlowProjectsPage(pageURL) {
			result, err := session.client.command(flowCtx, "storage.getCookies", map[string]any{})
			if err != nil {
				return errors.New("无法读取 Google Flow 登录状态")
			}
			items, _ := result["cookies"].([]any)
			if cookies := flowCookieSnapshot(items, time.Now()); len(cookies) > 0 {
				snapshot, err := json.Marshal(cookies)
				if err != nil {
					return errors.New("无法编码 Google Flow 登录状态")
				}
				defer clear(snapshot)
				options.View.setStatus(liveViewSaving)
				// 接入方用 Flow 返回的身份核对 studioEmail；Cookie 的存在不是身份确认。
				return options.FlowConnect(flowCtx, studioEmail, snapshot)
			}
		} else if err != nil && flowCtx.Err() == nil && !retryablePageEvaluation(err) {
			return errors.New("无法读取 Google Flow 登录页")
		}
		if waitContext(flowCtx, time.Second) != nil {
			return errors.New("Google Flow 登录已取消或超时")
		}
	}
}

func isFlowProjectsPage(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Scheme != "https" || u.Host != "flow.google.com" || u.User != nil {
		return false
	}
	return u.Path == "/projects" || u.Path == "/projects/" || strings.HasPrefix(u.Path, "/project/")
}

// flowCookieSnapshot 仅保留 Flow2API 需要的 Flow 会话及共享 Google 登录 Cookie；移除其他站点、分区及过期的 Cookie。
func flowCookieSnapshot(items []any, now time.Time) []storageCookie {
	var cookies []storageCookie
	var hasFlowSession, hasGoogleSession bool
	for _, raw := range items {
		value, _ := raw.(map[string]any)
		if partition, ok := value["partitionKey"]; ok && partition != nil && partition != "" {
			continue
		}
		cookie, ok := decodeStorageCookie(value)
		if !ok || cookie.Value == "" || (cookie.Expires >= 0 && cookie.Expires <= float64(now.Unix())) ||
			(cookie.Path != "/" && cookie.Path != "/projects") {
			continue
		}
		switch strings.ToLower(cookie.Domain) {
		case "flow.google.com", ".flow.google.com":
			if cookie.Name != "OSID" && cookie.Name != "__Secure-OSID" {
				continue
			}
			hasFlowSession = true
		case ".google.com":
			switch cookie.Name {
			case "SID", "HSID", "SSID", "APISID", "SAPISID", "__Secure-1PSID", "__Secure-3PSID":
				hasGoogleSession = true
			default:
				continue
			}
		default:
			continue
		}
		cookies = append(cookies, cookie)
	}
	if !hasFlowSession || !hasGoogleSession {
		return nil
	}
	return cookies
}
