// Package gateway publishes the server as a joinable Xbox Live world (friends tab) and relays the players that join it to BDS.
// Architecture and open questions: docs/gateway.md.
package gateway

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/df-mc/go-xsapi/v2"
	"github.com/df-mc/go-xsapi/v2/presence"
	"github.com/df-mc/go-xsapi/v2/xal"
	"github.com/df-mc/go-xsapi/v2/xal/sisu"
	"golang.org/x/oauth2"
)

// minecraftAndroid is the SISU configuration of Minecraft: Bedrock Edition on Android (the same title the friends tab shows).
var minecraftAndroid = sisu.Config{
	Config: xal.Config{
		Device: xal.Device{
			Type:    xal.DeviceTypeAndroid,
			Version: "13",
		},
		UserAgent: "XAL Android 2025.04.20250326.000",
		TitleID:   1739947436,
		Sandbox:   "RETAIL",
	},
	ClientID:    "0000000048183522",
	RedirectURI: "ms-xal-0000000048183522://auth",
}

// DefaultTokenCache is where `tcc-gateway login` stores the alt account's refresh token. It is a secret: never commit or share it.
const DefaultTokenCache = "data/gateway/token_cache.json"

type cachedAuth struct {
	Token *oauth2.Token `json:"token"`
}

// Account is a logged-in Xbox account.
type Account struct {
	Session *sisu.Session
	Client  *xsapi.Client
}

// Close releases the Xbox connections.
func (a *Account) Close() error {
	if a.Client != nil {
		return a.Client.Close()
	}
	return nil
}

// HasToken reports whether a login is cached (it is not validated).
func HasToken(cacheFile string) bool {
	tok, err := loadToken(cacheFile)
	return err == nil && tok != nil
}

// Login signs in with the cached token. When there is none (or `force` is set) it runs the device-code flow: onCode is called with the
// URL and the code that the person owning the account has to enter in a browser.
func Login(ctx context.Context, cacheFile string, force bool, onCode func(verificationURI, userCode string)) (*Account, error) {
	if !force {
		if tok, err := loadToken(cacheFile); err == nil && tok != nil {
			acc, err := accountFromToken(tok, cacheFile)
			if err == nil {
				return acc, nil
			}
			return nil, fmt.Errorf("cached login failed (run `tcc-gateway login -force`): %w", err)
		}
	}
	da, err := minecraftAndroid.DeviceAuth(ctx)
	if err != nil {
		return nil, fmt.Errorf("device auth request: %w", err)
	}
	onCode(da.VerificationURI, da.UserCode)
	pollCtx, cancel := context.WithTimeout(ctx, 10*time.Minute)
	defer cancel()
	tok, err := minecraftAndroid.DeviceAccessToken(pollCtx, da)
	if err != nil {
		return nil, fmt.Errorf("waiting for the login: %w", err)
	}
	if err := saveToken(cacheFile, tok); err != nil {
		return nil, fmt.Errorf("save token: %w", err)
	}
	return accountFromToken(tok, cacheFile)
}

func accountFromToken(tok *oauth2.Token, cacheFile string) (*Account, error) {
	msa := minecraftAndroid.TokenSource(context.Background(), tok)
	session := minecraftAndroid.New(msa, nil)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := session.UserToken(ctx); err != nil {
		var acct *sisu.AccountCreationRequiredError
		if errors.As(err, &acct) {
			return nil, fmt.Errorf("this Microsoft account has no Xbox profile yet, create one at %s", acct.SignupURL)
		}
		return nil, fmt.Errorf("request user token: %w", err)
	}
	client, err := xsapi.NewClient(session)
	if err != nil {
		return nil, fmt.Errorf("create xsapi client: %w", err)
	}
	// "Playing Minecraft" is what makes a world show up as joinable in the friends list.
	_, _ = client.Presence().Update(ctx, presence.TitleRequest{State: presence.StateActive})
	return &Account{Session: session, Client: client}, nil
}

func loadToken(file string) (*oauth2.Token, error) {
	data, err := os.ReadFile(file)
	if err != nil {
		return nil, err
	}
	var c cachedAuth
	if err := json.Unmarshal(data, &c); err != nil {
		return nil, err
	}
	return c.Token, nil
}

func saveToken(file string, tok *oauth2.Token) error {
	data, err := json.MarshalIndent(cachedAuth{Token: tok}, "", "  ")
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(file), 0o755); err != nil {
		return err
	}
	return os.WriteFile(file, data, 0o600)
}
