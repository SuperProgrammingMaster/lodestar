package gateway

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/df-mc/go-playfab/v2"
	"github.com/df-mc/go-xsapi/v2"
	"github.com/sandertv/gophertunnel/minecraft/protocol"
	"github.com/sandertv/gophertunnel/minecraft/service"
)

// ServiceTokenSource returns the token source for Minecraft's messaging (signaling) service: Xbox -> PlayFab login -> service token with
// the `mc-signaling-usewebsockets` treatment override, the same chain the game client uses.
func ServiceTokenSource(ctx context.Context, xbl *xsapi.Client) (service.TokenSource, error) {
	if xbl == nil {
		return nil, errors.New("no Xbox login")
	}
	ctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()

	discovery, err := service.Discover(ctx, service.ApplicationTypeMinecraftPE, protocol.CurrentVersion)
	if err != nil {
		return nil, fmt.Errorf("discover auth endpoints: %w", err)
	}
	env := new(service.AuthorizationEnvironment)
	if err := discovery.Environment(env); err != nil {
		return nil, fmt.Errorf("decode auth environment: %w", err)
	}
	pf, err := playfab.LoginWithXbox(ctx, env.PlayFabTitleID, xbl, playfab.ClientConfig{CreateAccount: true})
	if err != nil {
		return nil, fmt.Errorf("login to playfab: %w", err)
	}
	ticket, err := pf.SessionTicket(ctx)
	if err != nil {
		return nil, fmt.Errorf("playfab session ticket: %w", err)
	}
	return env.TokenSource(pf, service.TokenConfig{
		Device: service.DeviceConfig{TreatmentOverrides: []string{"mc-signaling-usewebsockets"}},
		User:   service.UserConfig{Token: ticket, TokenType: "PlayFab"},
	}), nil
}
