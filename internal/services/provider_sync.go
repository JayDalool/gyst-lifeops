package services

import (
	"context"
	"errors"
	"log/slog"
	"net/url"

	"lifeops-tracker/internal/services/providers"
)

func (s *Service) SyncExternalLink(ctx context.Context, id int64) error {
	link, err := s.Repo.ExternalLinkByID(id)
	if err != nil {
		return err
	}
	provider, ok := s.providerFor(link.Provider)
	if !ok {
		return userError(link.Provider + " does not support API sync")
	}
	// A revoked integration refuses at once; a revoke cancels a running fetch,
	// and a late answer saves nothing (GYST-201 K2).
	if s.Gate != nil && s.Gate.known[link.Provider] {
		tctx, release, gerr := s.Gate.Track(ctx, link.Provider)
		if gerr != nil {
			return userError(link.Provider + " is switched off.")
		}
		defer release()
		ctx = tctx
	}
	snapshot, err := provider.Fetch(ctx, link)
	if err == nil && s.Gate != nil && s.Gate.known[link.Provider] && s.Gate.Allowed(ctx, link.Provider) != nil {
		return userError(link.Provider + " is switched off.")
	}
	if err != nil {
		if errors.Is(err, providers.ErrHostNotAllowed) {
			host := ""
			if u, perr := url.Parse(link.URL); perr == nil {
				host = u.Hostname()
			}
			slog.Warn("provider failure", "event", "provider.failed", "provider", link.Provider, "link_id", link.ID, "host", host, "reason", "host not allowed")
		}
		return err
	}
	return s.Repo.UpdateExternalLinkSnapshot(id, snapshot.Title, snapshot.StatusText)
}

// providerFor builds the provider for a link, with the injected credentials.
func (s *Service) providerFor(name string) (providers.Provider, bool) {
	switch name {
	case "github":
		return providers.GitHub{Client: providers.ClientWith(s.ProviderTransport), Token: s.ProviderCreds.GitHubToken}, true
	case "jira":
		return providers.Jira{Client: providers.ClientWith(s.ProviderTransport), Email: s.ProviderCreds.JiraEmail, Token: s.ProviderCreds.JiraToken, BaseURL: s.ProviderCreds.JiraBaseURL}, true
	case "slack":
		return providers.Slack{Client: providers.ClientWith(s.ProviderTransport), Token: s.ProviderCreds.SlackToken}, true
	}
	return nil, false
}
