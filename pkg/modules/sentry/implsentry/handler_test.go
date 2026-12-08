package implsentry

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"hanzo.ai/o11y/pkg/http/routing"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"hanzo.ai/o11y/pkg/modules/sentry"
	"hanzo.ai/o11y/pkg/types"
	"hanzo.ai/o11y/pkg/types/authtypes"
	"hanzo.ai/o11y/pkg/types/errortrackingtypes"
	"hanzo.ai/o11y/pkg/types/sentrytypes"
	"hanzo.ai/o11y/pkg/valuer"
)

// stubSentry answers only the calls under test; the embedded interface carries
// the rest, so this fake says exactly which method the route reaches.
type stubSentry struct {
	sentry.Module
	gotEventID       string
	gotEventOrg      valuer.UUID
	gotProject       valuer.UUID
	gotIssuesOrg     valuer.UUID
	gotIssuesProject *valuer.UUID
	projects         []*sentrytypes.GettableProject
	listProjectCalls int
}

func (s *stubSentry) GetEvent(_ context.Context, orgID, projectID valuer.UUID, eventID string) (*sentrytypes.Event, error) {
	s.gotEventOrg, s.gotProject, s.gotEventID = orgID, projectID, eventID
	return &sentrytypes.Event{}, nil
}

func (s *stubSentry) ListProjects(_ context.Context, _ valuer.UUID) (*sentrytypes.GettableProjects, error) {
	s.listProjectCalls++
	return &sentrytypes.GettableProjects{Items: s.projects, Total: len(s.projects)}, nil
}

func (s *stubSentry) ListIssues(_ context.Context, orgID valuer.UUID, projectID *valuer.UUID, _ *errortrackingtypes.IssuesQuery, _ sentrytypes.Window) (*errortrackingtypes.GettableIssues, error) {
	s.gotIssuesOrg, s.gotIssuesProject = orgID, projectID
	return &errortrackingtypes.GettableIssues{}, nil
}

// The event route carries BOTH kinds of value: the event id is a PATH segment and
// the project is a QUERY value. Conflating them would read the wrong half of the
// URL and answer another project's event, so one request pins both.
func TestGetEventReadsThePathIDAndTheQueryProject(t *testing.T) {
	module := &stubSentry{}
	org, project := valuer.GenerateUUID(), valuer.GenerateUUID()

	router := routing.Serve(http.MethodGet, "/v1/o11y/sentinel/events/{id}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		NewHandler(module).GetEvent(w, r.WithContext(authtypes.NewContextWithClaims(r.Context(), authtypes.Claims{OrgID: org.String()})))
	}))

	req := httptest.NewRequest(http.MethodGet, "/v1/o11y/sentinel/events/ev-42?project="+project.String(), http.NoBody)

	rec := httptest.NewRecorder()
	router.ServeHTTP(rec, req)

	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, "ev-42", module.gotEventID)
	assert.Equal(t, project, module.gotProject)
	assert.Equal(t, org, module.gotEventOrg)
	assert.Equal(t, 0, module.listProjectCalls, "UUID fast-paths without listing projects")
}

func TestListIssuesResolvesProjectSlugAndName(t *testing.T) {
	org, cloudID, appID := valuer.GenerateUUID(), valuer.GenerateUUID(), valuer.GenerateUUID()
	projects := []*sentrytypes.GettableProject{
		{Project: &sentrytypes.Project{Identifiable: types.Identifiable{ID: cloudID}, OrgID: org, Slug: "hanzo-cloud", Name: "Hanzo Cloud"}},
		{Project: &sentrytypes.Project{Identifiable: types.Identifiable{ID: appID}, OrgID: org, Slug: "hanzo-app", Name: "Hanzo App"}},
	}

	t.Run("slug resolves case-insensitively", func(t *testing.T) {
		module := &stubSentry{projects: projects}
		req := httptest.NewRequest(http.MethodGet, "/v1/o11y/sentinel/issues?project=Hanzo-Cloud", http.NoBody)
		req = req.WithContext(authtypes.NewContextWithClaims(req.Context(), authtypes.Claims{OrgID: org.String()}))
		rec := httptest.NewRecorder()

		NewHandler(module).ListIssues(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NotNil(t, module.gotIssuesProject)
		assert.Equal(t, cloudID, *module.gotIssuesProject)
		assert.Equal(t, 1, module.listProjectCalls)
	})

	t.Run("name resolves when slug differs", func(t *testing.T) {
		module := &stubSentry{projects: projects}
		req := httptest.NewRequest(http.MethodGet, "/v1/o11y/sentinel/issues?project=Hanzo+App", http.NoBody)
		req = req.WithContext(authtypes.NewContextWithClaims(req.Context(), authtypes.Claims{OrgID: org.String()}))
		rec := httptest.NewRecorder()

		NewHandler(module).ListIssues(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NotNil(t, module.gotIssuesProject)
		assert.Equal(t, appID, *module.gotIssuesProject)
	})

	t.Run("uuid fast-paths without listing projects", func(t *testing.T) {
		module := &stubSentry{projects: projects}
		req := httptest.NewRequest(http.MethodGet, "/v1/o11y/sentinel/issues?project="+cloudID.String(), http.NoBody)
		req = req.WithContext(authtypes.NewContextWithClaims(req.Context(), authtypes.Claims{OrgID: org.String()}))
		rec := httptest.NewRecorder()

		NewHandler(module).ListIssues(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		require.NotNil(t, module.gotIssuesProject)
		assert.Equal(t, cloudID, *module.gotIssuesProject)
		assert.Equal(t, 0, module.listProjectCalls)
	})

	t.Run("unknown slug returns 404", func(t *testing.T) {
		module := &stubSentry{projects: projects}
		req := httptest.NewRequest(http.MethodGet, "/v1/o11y/sentinel/issues?project=does-not-exist", http.NoBody)
		req = req.WithContext(authtypes.NewContextWithClaims(req.Context(), authtypes.Claims{OrgID: org.String()}))
		rec := httptest.NewRecorder()

		NewHandler(module).ListIssues(rec, req)

		assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "sentry_not_found")
	})
}

func TestGetEventResolvesProjectSlugAndRejectsEmpty(t *testing.T) {
	org, cloudID := valuer.GenerateUUID(), valuer.GenerateUUID()
	projects := []*sentrytypes.GettableProject{
		{Project: &sentrytypes.Project{Identifiable: types.Identifiable{ID: cloudID}, OrgID: org, Slug: "hanzo-cloud", Name: "Hanzo Cloud"}},
	}

	t.Run("slug resolves", func(t *testing.T) {
		module := &stubSentry{projects: projects}
		router := routing.Serve(http.MethodGet, "/v1/o11y/sentinel/events/{id}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			NewHandler(module).GetEvent(w, r.WithContext(authtypes.NewContextWithClaims(r.Context(), authtypes.Claims{OrgID: org.String()})))
		}))
		req := httptest.NewRequest(http.MethodGet, "/v1/o11y/sentinel/events/ev-7?project=hanzo-cloud", http.NoBody)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		assert.Equal(t, cloudID, module.gotProject)
	})

	t.Run("empty project returns 400", func(t *testing.T) {
		module := &stubSentry{projects: projects}
		router := routing.Serve(http.MethodGet, "/v1/o11y/sentinel/events/{id}", http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			NewHandler(module).GetEvent(w, r.WithContext(authtypes.NewContextWithClaims(r.Context(), authtypes.Claims{OrgID: org.String()})))
		}))
		req := httptest.NewRequest(http.MethodGet, "/v1/o11y/sentinel/events/ev-7", http.NoBody)
		rec := httptest.NewRecorder()
		router.ServeHTTP(rec, req)

		assert.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
		assert.Contains(t, rec.Body.String(), "sentry_invalid_input")
	})
}
