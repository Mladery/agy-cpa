package cliproxy

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/router-for-me/CLIProxyAPI/v7/internal/registry"
	coreauth "github.com/router-for-me/CLIProxyAPI/v7/sdk/cliproxy/auth"
	log "github.com/sirupsen/logrus"
)

// gemAppCatalogRefreshInterval is how often the catalog of each connected browser
// is re-read.
//
// The first read happens while the page tokens are still settling, and it fails
// often enough that relying on auth registration alone leaves the channel
// advertising whatever the failed read fell back to until the browser happens to
// reconnect. Re-reading on a timer lets a recovered catalog reach the registry
// on its own.
const gemAppCatalogRefreshInterval = 3 * time.Minute

var gemAppCatalogRefresherOnce sync.Once

// gemAppModelLister is implemented by executors that can report a live,
// credential-scoped model catalog instead of a static list.
type gemAppModelLister interface {
	Models(ctx context.Context, auth *coreauth.Auth) []*registry.ModelInfo
}

// gemAppModelsForAuth asks the Gemini app executor which models this credential
// can select. The app populates its picker per account, so the answer differs
// between a free account and a paid one and cannot be cached globally.
func (s *Service) gemAppModelsForAuth(ctx context.Context, auth *coreauth.Auth) []*registry.ModelInfo {
	if s == nil || s.coreManager == nil || auth == nil {
		return nil
	}
	provider, ok := s.coreManager.Executor("gemapp")
	if !ok || provider == nil {
		log.Debugf("gemapp catalog skipped for %s: executor not registered yet", auth.ID)
		return nil
	}
	lister, ok := provider.(gemAppModelLister)
	if !ok {
		log.Debugf("gemapp catalog skipped for %s: executor does not expose Models()", auth.ID)
		return nil
	}
	models := lister.Models(ctx, auth)
	if len(models) == 0 {
		log.Debugf("gemapp catalog empty for %s, using builtin entries", auth.ID)
	}
	return models
}

// gemAppModelIDs joins model identifiers for logging.
func gemAppModelIDs(models []*registry.ModelInfo) string {
	if len(models) == 0 {
		return ""
	}
	ids := make([]string, 0, len(models))
	for _, model := range models {
		if model != nil {
			ids = append(ids, model.ID)
		}
	}
	return strings.Join(ids, ", ")
}

// refreshGemAppModelsForAuth re-registers one credential's models after its live
// catalog changed.
//
// The scheduler snapshots a credential's model set at registration time, so a
// catalog that changed afterwards stays invisible until something re-registers
// it — and until then every request for the new models answers "no auth
// available". The executor calls this through its catalog-change hook.
func (s *Service) refreshGemAppModelsForAuth(authID string) {
	authID = strings.TrimSpace(authID)
	if s == nil || s.coreManager == nil || authID == "" {
		return
	}
	auth, ok := s.coreManager.GetByID(authID)
	if !ok || auth == nil || auth.Disabled {
		return
	}
	if !s.refreshModelRegistrationForAuth(auth) {
		log.Debugf("gemapp catalog change: model re-registration skipped for %s", authID)
		return
	}
	log.Infof("gemapp catalog change: models re-registered for %s", authID)
}

// startGemAppCatalogRefresher starts the periodic catalogue refresh. It is
// idempotent: the first browser connection arms it and later ones reuse it.
func (s *Service) startGemAppCatalogRefresher() {
	if s == nil {
		return
	}
	gemAppCatalogRefresherOnce.Do(func() {
		go func() {
			ticker := time.NewTicker(gemAppCatalogRefreshInterval)
			defer ticker.Stop()
			for range ticker.C {
				s.refreshGemAppCatalogs()
			}
		}()
	})
}

// refreshGemAppCatalogs re-registers models for every connected browser.
func (s *Service) refreshGemAppCatalogs() {
	if s == nil || s.coreManager == nil {
		return
	}
	for _, auth := range s.coreManager.List() {
		if auth == nil || auth.Disabled || !coreauth.IsGemAppAuth(auth) {
			continue
		}
		s.refreshGemAppModelsForAuth(auth.ID)
	}
}
