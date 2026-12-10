package connector

import (
	"context"
	"io"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"maunium.net/go/mautrix/bridgev2"
)

type loginTransport func(*http.Request) (*http.Response, error)

func (f loginTransport) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestLoginRemoteResponses(t *testing.T) {
	for _, flow := range []string{LoginFlowIDWeb, LoginFlowIDToken} {
		for _, body := range []string{`{"meta":{"code":401,"errors":["secret-token"]}}`, `{"response":{"name":"No ID"},"meta":{"code":200}}`} {
			t.Run(flow+body, func(t *testing.T) {
				previous := http.DefaultTransport
				http.DefaultTransport = loginTransport(func(r *http.Request) (*http.Response, error) {
					if r.Header.Get("X-Access-Token") != "secret-token" || r.URL.Query().Has("token") {
						t.Error("token must only be sent in the authentication header")
					}
					code := 200
					if strings.Contains(body, "401") {
						code = 401
					}
					return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(body)), Header: make(http.Header)}, nil
				})
				t.Cleanup(func() { http.DefaultTransport = previous })
				process, err := (&GMConnector{}).CreateLogin(context.Background(), nil, flow)
				if err != nil {
					t.Fatal(err)
				}
				defer process.Cancel()
				var result *bridgev2.LoginStep
				if flow == LoginFlowIDWeb {
					result, err = process.(bridgev2.LoginProcessCookies).SubmitCookies(context.Background(), map[string]string{"token": "secret-token"})
				} else {
					result, err = process.(bridgev2.LoginProcessUserInput).SubmitUserInput(context.Background(), map[string]string{"token": "secret-token"})
				}
				if result != nil || err == nil || strings.Contains(err.Error(), "secret-token") {
					t.Fatalf("unsafe login result: %v, %v", result, err)
				}
			})
		}
	}
}

func TestSSOLogin(t *testing.T) {
	for _, flow := range []string{LoginFlowIDGoogle, LoginFlowIDMicrosoft, LoginFlowIDApple} {
		t.Run(flow, func(t *testing.T) {
			var sentTokens []string
			previous := http.DefaultTransport
			http.DefaultTransport = loginTransport(func(r *http.Request) (*http.Response, error) {
				sentTokens = append(sentTokens, r.Header.Get("X-Access-Token"))
				return &http.Response{StatusCode: 401, Body: io.NopCloser(strings.NewReader(`{"meta":{"code":401}}`)), Header: make(http.Header)}, nil
			})
			t.Cleanup(func() { http.DefaultTransport = previous })

			process, err := (&GMConnector{}).CreateLogin(context.Background(), nil, flow)
			if err != nil {
				t.Fatal(err)
			}
			defer process.Cancel()
			step, err := process.Start(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if step.Type != bridgev2.LoginStepTypeCookies || step.StepID != loginStepIDSSO {
				t.Fatalf("unexpected step %s %s", step.Type, step.StepID)
			}
			signIn, err := url.Parse(step.CookiesParams.URL)
			if err != nil {
				t.Fatal(err)
			}
			query := signIn.Query()
			state := query.Get("state")
			if signIn.Host != "web.groupme.com" || signIn.Path != "/signin" || query.Get("desktop_auth") != "1" || query.Get("provider") != flow || state == "" {
				t.Fatalf("unexpected sign-in URL %s", step.CookiesParams.URL)
			}
			source := step.CookiesParams.Fields[0].Sources[0]
			if source.Type != bridgev2.LoginCookieTypeRedirectURL || !regexp.MustCompile(source.RequestURLRegex).MatchString("groupme://oauth/callback#access_token=x&state="+state) {
				t.Fatalf("callback source doesn't match GroupMe's handoff URL: %+v", source)
			}

			cookies := process.(bridgev2.LoginProcessCookies)
			_, err = cookies.SubmitCookies(context.Background(), map[string]string{
				loginFieldSSOCallback: "groupme://oauth/callback#access_token=stolen&state=other",
			})
			if err == nil || len(sentTokens) != 0 {
				t.Fatalf("callback with another login's state was accepted: %v, sent %v", err, sentTokens)
			}

			callback := map[string]string{
				loginFieldSSOCallback: "groupme://oauth/callback#access_token=" + url.QueryEscape("tok/en+1") + "&state=" + url.QueryEscape(state),
			}
			_, err = cookies.SubmitCookies(context.Background(), callback)
			if err == nil || len(sentTokens) != 1 || sentTokens[0] != "tok/en+1" {
				t.Fatalf("expected the decoded token to be validated once, got %v, sent %v", err, sentTokens)
			}
			_, err = cookies.SubmitCookies(context.Background(), callback)
			if err == nil || len(sentTokens) != 2 {
				t.Fatalf("retrying after a failed token check should validate the token again, got %v, sent %v", err, sentTokens)
			}
		})
	}
}
