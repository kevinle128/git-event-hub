package httpapi

import (
	"encoding/json"
	"net/http"
	"regexp"

	"github.com/labstack/echo/v4"
	"go.uber.org/zap"

	"git-event-hub/internal/api"
	"git-event-hub/internal/sink"
	"git-event-hub/internal/store"
	"git-event-hub/pkg/prevents"
)

// consumerRE is the format of a consumer name. It holds no "/", so the name
// fits in a queue name ("consumer/<name>").
var consumerRE = regexp.MustCompile(`^[a-zA-Z0-9._:-]{1,128}$`)

const (
	maxSubscriptionBody = 64 << 10
	maxSecretBytes      = 1024
	maxURLBytes         = 2048
)

// CheckAdmin implements GET /api/admin/check. The admin guard has already
// accepted the token.
func (s *Server) CheckAdmin(c echo.Context) error {
	return c.JSON(http.StatusOK, api.AdminCheck{Status: "ok"})
}

// PutSubscription implements PUT /api/subscriptions/{consumer}.
func (s *Server) PutSubscription(c echo.Context, consumer string) error {
	if !consumerRE.MatchString(consumer) {
		return badConsumer(c)
	}
	r := c.Request()
	r.Body = http.MaxBytesReader(c.Response(), r.Body, maxSubscriptionBody)
	var in api.SubscriptionInput
	if err := json.NewDecoder(r.Body).Decode(&in); err != nil {
		return c.JSON(http.StatusBadRequest, api.Error{Error: "body is not valid JSON for a subscription"})
	}
	kinds, providers, msg := validateSubscription(in)
	if msg != "" {
		return c.JSON(http.StatusBadRequest, api.Error{Error: msg})
	}
	saved, err := s.hub.SaveConsumer(r.Context(), store.Consumer{
		Name: consumer, URL: in.Url, Secret: in.Secret, Kinds: kinds, Providers: providers,
	})
	if err != nil {
		s.log.Error("save subscription failed", zap.String("consumer", consumer), zap.Error(err))
		return c.JSON(http.StatusInternalServerError, api.Error{Error: "storage error"})
	}
	return c.JSON(http.StatusOK, subscriptionOf(saved))
}

// GetSubscription implements GET /api/subscriptions/{consumer}.
func (s *Server) GetSubscription(c echo.Context, consumer string) error {
	if !consumerRE.MatchString(consumer) {
		return badConsumer(c)
	}
	got, ok, err := s.hub.Store().GetConsumer(c.Request().Context(), consumer)
	if err != nil {
		s.log.Error("read subscription failed", zap.String("consumer", consumer), zap.Error(err))
		return c.JSON(http.StatusInternalServerError, api.Error{Error: "storage error"})
	}
	if !ok {
		return c.JSON(http.StatusNotFound, api.Error{Error: "no such subscription"})
	}
	return c.JSON(http.StatusOK, subscriptionOf(got))
}

// DeleteSubscription implements DELETE /api/subscriptions/{consumer}.
func (s *Server) DeleteSubscription(c echo.Context, consumer string) error {
	if !consumerRE.MatchString(consumer) {
		return badConsumer(c)
	}
	if err := s.hub.DeleteConsumer(c.Request().Context(), consumer); err != nil {
		s.log.Error("delete subscription failed", zap.String("consumer", consumer), zap.Error(err))
		return c.JSON(http.StatusInternalServerError, api.Error{Error: "storage error"})
	}
	return c.NoContent(http.StatusNoContent)
}

func badConsumer(c echo.Context) error {
	return c.JSON(http.StatusBadRequest, api.Error{Error: "consumer must be 1 to 128 characters of a-z, A-Z, 0-9, '.', '_', ':' and '-'"})
}

// validateSubscription checks a body and returns its kinds and providers
// without repeats. msg is not empty when the body is refused. Empty lists are
// refused: elsewhere an empty list means "all", and a subscription must name
// what it wants.
func validateSubscription(in api.SubscriptionInput) (kinds, providers []string, msg string) {
	switch {
	case len(in.Url) > maxURLBytes || sink.ValidateURL(in.Url) != nil:
		return nil, nil, "url must be an absolute http or https URL"
	case in.Secret == "" || len(in.Secret) > maxSecretBytes:
		return nil, nil, "secret must be 1 to 1024 bytes"
	case len(in.Kinds) == 0:
		return nil, nil, "kinds must not be empty"
	case len(in.Providers) == 0:
		return nil, nil, "providers must not be empty"
	}
	seen := map[string]bool{}
	for _, k := range in.Kinds {
		if !prevents.ValidKind(prevents.Kind(k)) {
			return nil, nil, "kinds holds a value that is not an event kind"
		}
		if !seen[string(k)] {
			seen[string(k)] = true
			kinds = append(kinds, string(k))
		}
	}
	seen = map[string]bool{}
	for _, p := range in.Providers {
		if !prevents.ValidProvider(prevents.Provider(p)) {
			return nil, nil, "providers holds a value that is not github or gitlab"
		}
		if !seen[string(p)] {
			seen[string(p)] = true
			providers = append(providers, string(p))
		}
	}
	return kinds, providers, ""
}

func subscriptionOf(c store.Consumer) api.Subscription {
	return api.Subscription{
		Id: c.ID, Consumer: c.Name, Url: c.URL, Kinds: c.Kinds, Providers: c.Providers,
		CreatedAt: c.CreatedAt, UpdatedAt: c.UpdatedAt,
	}
}
