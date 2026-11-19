package agent

import (
	"bufio"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"time"
)

const (
	antigravityAuthEndpoint     = "https://accounts.google.com/o/oauth2/v2/auth"
	antigravityUserInfoEndpoint = "https://www.googleapis.com/oauth2/v1/userinfo?alt=json"
	antigravityCallbackPort     = 51121
	antigravityCallbackPath     = "/oauth-callback"
	antigravityLoginTimeout     = 5 * time.Minute
)

var antigravityOAuthScopes = []string{
	"https://www.googleapis.com/auth/cloud-platform",
	"https://www.googleapis.com/auth/userinfo.email",
	"https://www.googleapis.com/auth/userinfo.profile",
	"https://www.googleapis.com/auth/cclog",
	"https://www.googleapis.com/auth/experimentsandconfigs",
}

// AntigravityLoginOptions 允许测试替换端点与输入流，默认留空使用标准配置。
type AntigravityLoginOptions struct {
	AuthEndpoint     string
	TokenEndpoint    string
	UserInfoEndpoint string
	ListenAddr       string
	RedirectURI      string
	Stdin            io.Reader
	SkipBrowser      bool
	SkipVerify       bool
}

// LoginAntigravity 执行一次性 Google OAuth 浏览器授权，将独立凭据以 0600 权限写入 token_path。
func LoginAntigravity(ctx context.Context, cfg AntigravityConfig, out io.Writer) error {
	return LoginAntigravityWithOptions(ctx, cfg, out, AntigravityLoginOptions{})
}

// LoginAntigravityWithOptions 支持自定义端点的 OAuth 登录实现。
func LoginAntigravityWithOptions(ctx context.Context, cfg AntigravityConfig, out io.Writer, opts AntigravityLoginOptions) error {
	if strings.TrimSpace(cfg.ClientID) == "" || strings.TrimSpace(cfg.ClientSecret) == "" {
		return fmt.Errorf("缺少 antigravity.client_id 或 client_secret，请先在配置文件或同目录 .env 中配置")
	}
	targetPath := strings.TrimSpace(expandHome(cfg.TokenPath))
	if targetPath == "" {
		return fmt.Errorf("antigravity.token_path 不能为空")
	}

	authEndpoint := firstNonEmptyStr(opts.AuthEndpoint, antigravityAuthEndpoint)
	tokenEndpoint := firstNonEmptyStr(opts.TokenEndpoint, antigravityTokenURL)
	userInfoEndpoint := firstNonEmptyStr(opts.UserInfoEndpoint, antigravityUserInfoEndpoint)
	redirectURI := firstNonEmptyStr(opts.RedirectURI, fmt.Sprintf("http://localhost:%d%s", antigravityCallbackPort, antigravityCallbackPath))
	listenAddr := firstNonEmptyStr(opts.ListenAddr, fmt.Sprintf("127.0.0.1:%d", antigravityCallbackPort))

	state, err := randomHexState(16)
	if err != nil {
		return fmt.Errorf("生成 OAuth state 失败: %w", err)
	}
	authURL := buildAntigravityAuthURL(authEndpoint, cfg.ClientID, redirectURI, state)

	loginCtx, cancel := context.WithTimeout(ctx, antigravityLoginTimeout)
	defer cancel()

	codeCh := make(chan string, 2)
	errCh := make(chan error, 2)

	// 尝试启动本地回环回调监听；若端口被占用则降级为手动粘贴回调 URL。
	listener, listenErr := net.Listen("tcp", listenAddr)
	var server *http.Server
	if listenErr == nil {
		mux := http.NewServeMux()
		mux.HandleFunc(antigravityCallbackPath, func(w http.ResponseWriter, r *http.Request) {
			if errMsg := strings.TrimSpace(r.URL.Query().Get("error")); errMsg != "" {
				http.Error(w, "OAuth 授权失败: "+errMsg, http.StatusBadRequest)
				select {
				case errCh <- fmt.Errorf("Google OAuth 返回错误: %s", errMsg):
				default:
				}
				return
			}
			if r.URL.Query().Get("state") != state {
				http.Error(w, "state 校验不匹配，请重新执行登录命令", http.StatusBadRequest)
				return
			}
			code := strings.TrimSpace(r.URL.Query().Get("code"))
			if code == "" {
				http.Error(w, "缺少 code 参数", http.StatusBadRequest)
				return
			}
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			_, _ = io.WriteString(w, "<!doctype html><html><body style=\"font-family:sans-serif;padding:2rem\"><h2>InfoHub Antigravity 额度只读授权成功</h2><p>可以关闭此页面并返回终端。</p></body></html>")
			select {
			case codeCh <- code:
			default:
			}
		})
		server = &http.Server{Handler: mux, ReadHeaderTimeout: 5 * time.Second}
		go func() {
			if serveErr := server.Serve(listener); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
				select {
				case errCh <- serveErr:
				default:
				}
			}
		}()
		defer func() {
			shutdownCtx, stop := context.WithTimeout(context.Background(), 2*time.Second)
			defer stop()
			_ = server.Shutdown(shutdownCtx)
		}()
	}

	fmt.Fprintln(out, "请在浏览器中登录你的主力 Google 账号完成授权：")
	fmt.Fprintf(out, "\n  %s\n\n", authURL)
	if listenErr != nil {
		fmt.Fprintf(out, "提示：本地端口 %s 已被占用（%v），授权后请将浏览器地址栏的完整回调 URL 粘贴到此处并回车：\n> ", listenAddr, listenErr)
	} else {
		fmt.Fprintln(out, "正在等待浏览器自动回调（如浏览器未自动跳转，也可直接粘贴完整回调 URL 并回车）...")
	}

	if !opts.SkipBrowser {
		openBrowserBestEffort(authURL)
	}

	stdin := opts.Stdin
	if stdin == nil {
		stdin = os.Stdin
	}
	go readManualAuthInput(stdin, state, codeCh, errCh)

	var code string
	select {
	case <-loginCtx.Done():
		return fmt.Errorf("等待 OAuth 授权超时或已取消: %w", loginCtx.Err())
	case authErr := <-errCh:
		return authErr
	case code = <-codeCh:
	}

	httpClient := &http.Client{Timeout: 15 * time.Second}
	exchanged, err := exchangeAntigravityCode(loginCtx, httpClient, tokenEndpoint, cfg.ClientID, cfg.ClientSecret, redirectURI, code)
	if err != nil {
		return err
	}
	if strings.TrimSpace(exchanged.RefreshToken) == "" {
		return fmt.Errorf("Google 未返回 refresh_token，请重试并在授权页确认同意离线访问")
	}

	email, _ := fetchGoogleUserEmail(loginCtx, httpClient, userInfoEndpoint, exchanged.AccessToken)
	expiry := time.Now().Add(time.Duration(exchanged.ExpiresIn) * time.Second).UTC().Format(time.RFC3339Nano)

	tokenData := antigravityTokenFile{
		ManagedBy: antigravityManagedBy,
		Email:     email,
	}
	tokenData.Token.AccessToken = exchanged.AccessToken
	tokenData.Token.RefreshToken = exchanged.RefreshToken
	tokenData.Token.Expiry = expiry

	if err := writeManagedTokenFile(targetPath, tokenData); err != nil {
		return fmt.Errorf("写入凭据文件失败 (%s): %w", targetPath, err)
	}

	if email != "" {
		fmt.Fprintf(out, "\n授权成功！绑定账号: %s\n", email)
	} else {
		fmt.Fprintln(out, "\n授权成功！")
	}
	fmt.Fprintf(out, "凭据已安全保存至: %s (权限 0600)\n", targetPath)

	if !opts.SkipVerify {
		verifyCfg := cfg
		verifyCfg.TokenPath = targetPath
		verifyCfg.DisableSwitchQuota = true
		verifyCfg.QuotaIntervalSeconds = 0
		client := NewAntigravityQuotaClient(verifyCfg)
		groups, verifyErr := client.FetchGroups(loginCtx)
		if verifyErr != nil {
			fmt.Fprintf(out, "提示：首次验证额度查询失败（不影响凭据保存）: %v\n", verifyErr)
		} else {
			fmt.Fprintf(out, "已验证读取到 %d 个额度分组：\n", len(groups))
			for _, g := range groups {
				if g.FiveHour.OK {
					fmt.Fprintf(out, "  - %s [5H]: 剩余 %.0f%% (重置 %s)\n", g.Name, max(0.0, 100.0-g.FiveHour.UsedPercent), g.FiveHour.ResetAt)
				}
				if g.Week.OK {
					fmt.Fprintf(out, "  - %s [Week]: 剩余 %.0f%% (重置 %s)\n", g.Name, max(0.0, 100.0-g.Week.UsedPercent), g.Week.ResetAt)
				}
			}
		}
	}
	return nil
}

func buildAntigravityAuthURL(endpoint, clientID, redirectURI, state string) string {
	params := url.Values{}
	params.Set("access_type", "offline")
	params.Set("client_id", clientID)
	params.Set("prompt", "consent")
	params.Set("redirect_uri", redirectURI)
	params.Set("response_type", "code")
	params.Set("scope", strings.Join(antigravityOAuthScopes, " "))
	params.Set("state", state)
	return endpoint + "?" + params.Encode()
}

func readManualAuthInput(r io.Reader, expectedState string, codeCh chan<- string, errCh chan<- error) {
	scanner := bufio.NewScanner(r)
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if line == "" {
			continue
		}
		code, err := extractAuthCodeFromInput(line, expectedState)
		if err != nil {
			select {
			case errCh <- err:
			default:
			}
			return
		}
		if code != "" {
			select {
			case codeCh <- code:
			default:
			}
			return
		}
	}
}

func extractAuthCodeFromInput(input, expectedState string) (string, error) {
	if strings.HasPrefix(input, "http://") || strings.HasPrefix(input, "https://") {
		parsed, err := url.Parse(input)
		if err != nil {
			return "", fmt.Errorf("解析回调 URL 失败: %w", err)
		}
		if errMsg := strings.TrimSpace(parsed.Query().Get("error")); errMsg != "" {
			return "", fmt.Errorf("回调 URL 包含错误: %s", errMsg)
		}
		if gotState := parsed.Query().Get("state"); gotState != "" && expectedState != "" && gotState != expectedState {
			return "", fmt.Errorf("回调 URL 的 state 不匹配，请粘贴本次生成的回调链接")
		}
		code := strings.TrimSpace(parsed.Query().Get("code"))
		if code == "" {
			return "", fmt.Errorf("回调 URL 中未找到 code 参数")
		}
		return code, nil
	}
	return input, nil
}

type oauthExchangeResponse struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

func exchangeAntigravityCode(ctx context.Context, httpClient *http.Client, endpoint, clientID, clientSecret, redirectURI, code string) (oauthExchangeResponse, error) {
	form := url.Values{
		"code":          {code},
		"client_id":     {clientID},
		"client_secret": {clientSecret},
		"redirect_uri":  {redirectURI},
		"grant_type":    {"authorization_code"},
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return oauthExchangeResponse{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return oauthExchangeResponse{}, fmt.Errorf("兑换 OAuth code 网络请求失败: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if err != nil {
		return oauthExchangeResponse{}, err
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return oauthExchangeResponse{}, fmt.Errorf("兑换 OAuth code 失败 (HTTP %d): %s", resp.StatusCode, strings.TrimSpace(string(body)))
	}
	var out oauthExchangeResponse
	if err := json.Unmarshal(body, &out); err != nil {
		return oauthExchangeResponse{}, fmt.Errorf("解析 OAuth token 响应失败: %w", err)
	}
	if strings.TrimSpace(out.AccessToken) == "" {
		return oauthExchangeResponse{}, fmt.Errorf("OAuth 响应缺少 access_token")
	}
	return out, nil
}

func fetchGoogleUserEmail(ctx context.Context, httpClient *http.Client, endpoint, accessToken string) (string, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, endpoint, nil)
	if err != nil {
		return "", err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	resp, err := httpClient.Do(req)
	if err != nil {
		return "", err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return "", fmt.Errorf("userinfo status %d", resp.StatusCode)
	}
	var payload struct {
		Email string `json:"email"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, 16<<10)).Decode(&payload); err != nil {
		return "", err
	}
	return strings.TrimSpace(payload.Email), nil
}

func randomHexState(byteLen int) (string, error) {
	buf := make([]byte, byteLen)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func openBrowserBestEffort(targetURL string) {
	var cmd *exec.Cmd
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", targetURL)
	case "linux":
		cmd = exec.Command("xdg-open", targetURL)
	default:
		return
	}
	_ = cmd.Start()
}

func firstNonEmptyStr(values ...string) string {
	for _, v := range values {
		if strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}
