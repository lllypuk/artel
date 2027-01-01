package main

import (
	"bytes"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"
	"uuid"

	"github.com/lllypuk/artel/internal/acp"
	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
	"github.com/lllypuk/artel/internal/localtest"
	"github.com/lllypuk/artel/internal/store"
)

type runRevmuxFixture struct {
	mu                  sync.Mutex
	projID              string
	repoDir             string
	existing            *app.ProjectSummary
	bindingSrc          app.BindingSource
	bindingVer          int64
	reviewMode          domain.ReviewMode
	reviewProf          *domain.ProfileRef
	checksProf          *domain.ProfileRef
	catalog             app.ACPProfileCatalogResponse
	lastAttach          *app.AttachProjectRequest
	lastCreateBody      map[string]any
	receipts            map[string]bool
	readinessBindingVer int64
	smokeCalled         int
	smokeConflict       bool
	lastSmokeBody       map[string]any
	createCalled        int
}

func (f *runRevmuxFixture) handler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		f.mu.Lock()
		defer f.mu.Unlock()
		switch {
		case r.URL.Path == "/healthz":
			_ = json.NewEncoder(w).Encode(map[string]any{"ok": true})
		case r.URL.Path == "/v1/projects" && r.Method == http.MethodGet:
			items := []app.ProjectSummary{}
			if f.existing != nil {
				items = append(items, *f.existing)
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"items": items})
		case r.URL.Path == "/v1/acp/profiles":
			_ = json.NewEncoder(w).Encode(f.catalog)
		case r.URL.Path == "/v1/projects/attach" && r.Method == http.MethodPost:
			f.handleAttach(w, r)
		case r.URL.Path == "/v1/projects/"+f.projID+"/smoke" && r.Method == http.MethodPost:
			f.smokeCalled++
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.lastSmokeBody = body
			if f.smokeConflict {
				w.WriteHeader(http.StatusConflict)
				_ = json.NewEncoder(w).Encode(map[string]any{"code": "conflict", "message": "project ACP binding version changed"})
				return
			}
			_ = json.NewEncoder(w).Encode(domain.ProjectSmokeReport{OK: true})
		case r.URL.Path == "/v1/projects/"+f.projID+"/readiness":
			f.handleReadiness(w)
		case strings.HasPrefix(r.URL.Path, "/acp/v1/receipts/") && r.Method == http.MethodGet:
			key := strings.TrimPrefix(r.URL.Path, "/acp/v1/receipts/")
			_ = json.NewEncoder(w).Encode(store.MutationReceiptStatus{Found: f.receipts[key]})
		case r.URL.Path == "/acp/v1/requests" && r.Method == http.MethodPost:
			f.createCalled++
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			f.lastCreateBody = body
			_ = json.NewEncoder(w).Encode(domain.Request{ID: uuid.NewV4().String(), ShortID: 42, ProjectID: f.projID, State: "todo"})
		default:
			http.NotFound(w, r)
		}
	}
}

func (f *runRevmuxFixture) handleAttach(w http.ResponseWriter, r *http.Request) {
	var req app.AttachProjectRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		http.Error(w, err.Error(), http.StatusBadRequest)
		return
	}
	f.lastAttach = &req
	mode := domain.ReviewModeCoordinator
	if req.ReviewMode != nil {
		mode = *req.ReviewMode
	}
	f.reviewMode = mode
	f.bindingSrc = app.BindingSourceDurable
	f.bindingVer = 1
	if req.Review != nil {
		f.reviewProf = &domain.ProfileRef{Name: req.Review.Name, Version: req.Review.Version}
	}
	if req.DeliveryChecks != nil {
		f.checksProf = &domain.ProfileRef{Name: req.DeliveryChecks.Name, Version: req.DeliveryChecks.Version}
	}
	p := app.ProjectSummary{ID: f.projID, Name: "demo", RootPath: f.repoDir, ReviewMode: mode, Version: 1}
	f.existing = &p
	_ = json.NewEncoder(w).Encode(map[string]any{
		"project": p,
		"binding": domain.ProjectACPBinding{ProjectID: f.projID, Version: 1},
	})
}

func (f *runRevmuxFixture) handleReadiness(w http.ResponseWriter) {
	ver := f.bindingVer
	if f.readinessBindingVer > 0 {
		ver = f.readinessBindingVer
	}
	var bv *int64
	if ver > 0 {
		bv = &ver
	}
	proj := app.ProjectSummary{ID: f.projID, Name: "demo", RootPath: f.repoDir, ReviewMode: f.reviewMode, Version: 1}
	if f.existing != nil {
		proj = *f.existing
	}
	_ = json.NewEncoder(w).Encode(app.ProjectReadinessReport{
		Ready:   true,
		Project: proj,
		Configured: app.ProjectConfiguredSummary{
			ReviewMode:                   f.reviewMode,
			ReviewRequiredForNewRequests: f.reviewMode == domain.ReviewModeRevmux,
			BindingSource:                f.bindingSrc,
			BindingVersion:               bv,
			DeveloperProfileConfigured:   true,
			DeveloperProfile:             &domain.ProfileRef{Name: "dev-pi", Version: strings.Repeat("a", 64)},
			ReviewProfile:                f.reviewProf,
			DeliveryChecksProfile:        f.checksProf,
			RevmuxConfigured:             f.reviewProf != nil,
		},
	})
}

func TestArtelRunDefaultsMandatoryRevmuxWhenAvailableAndGuardsDeliveryChecks(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	repoDir, _ := initTempGitRepoForArtelTest(t)
	tokPath, _ := writePrivateOwnerToken(t)
	fx := &runRevmuxFixture{
		projID:     uuid.NewV4().String(),
		repoDir:    repoDir,
		bindingSrc: app.BindingSourceNone,
		catalog: app.ACPProfileCatalogResponse{
			ACPConfigLoaded: true,
			Profiles:        []acp.SafeRoleProfileSummary{{Name: "dev-pi", Version: strings.Repeat("a", 64)}},
			ReviewProfiles:  []acp.SafeReviewProfileSummary{{Name: "revmux-default", Version: strings.Repeat("b", 64)}},
			DeliveryCheckProfiles: []acp.SafeDeliveryCheckProfileSummary{
				{Name: "go-checks", Version: strings.Repeat("c", 64), CheckNames: []string{"unit"}},
			},
		},
	}
	srv := localtest.NewServer(t, fx.handler())
	t.Cleanup(srv.Close)
	origDiscover := discoverArtelDaemon
	t.Cleanup(func() { discoverArtelDaemon = origDiscover })
	discoverArtelDaemon = func(_ string) (local.DaemonConnection, error) { return localtest.Daemon(t, srv.URL), nil }

	// Confirm attach=y, smoke=n -> revmux automatically enabled as mandatory, delivery_checks NOT silently bound.
	var out, errOut bytes.Buffer
	code := runTaskCmd([]string{
		"--root", repoDir, "--endpoint", srv.URL, "--token-file", tokPath,
		"Ship feature",
	}, strings.NewReader("y\nn\n"), &out, &errOut)
	if code != 0 {
		t.Fatalf("expected exit 0, got %d\nstdout=%s\nstderr=%s", code, out.String(), errOut.String())
	}
	if fx.lastAttach == nil || fx.lastAttach.ReviewMode == nil || *fx.lastAttach.ReviewMode != domain.ReviewModeRevmux {
		t.Fatalf("expected review_mode=revmux in attach payload, got %+v", fx.lastAttach)
	}
	if fx.lastAttach.Review == nil || fx.lastAttach.Review.Name != "revmux-default" {
		t.Fatalf("expected auto-selected revmux-default review profile, got %+v", fx.lastAttach.Review)
	}
	if fx.lastAttach.DeliveryChecks != nil {
		t.Fatalf("expected delivery_checks NOT to be silently auto-attached, got %+v", fx.lastAttach.DeliveryChecks)
	}
	if !strings.Contains(out.String(), "Режим ревью: revmux (профиль revmux-default, обязательное)") {
		t.Fatalf("expected mandatory revmux preview line, got:\n%s", out.String())
	}
	if !strings.Contains(out.String(), "Проверки кандидата: не настроены (доступны: go-checks") {
		t.Fatalf("expected available delivery_checks hint in preview, got:\n%s", out.String())
	}

	// Regression: if binding version advances between attach (v1) and readiness (v2)
	// with unchanged project.version, artel run MUST fail closed with 0 smoke & 0 create POST.
	fxDrift := &runRevmuxFixture{
		projID:              uuid.NewV4().String(),
		repoDir:             repoDir,
		bindingSrc:          app.BindingSourceNone,
		readinessBindingVer: 2,
		catalog:             fx.catalog,
	}
	srvDrift := localtest.NewServer(t, fxDrift.handler())
	t.Cleanup(srvDrift.Close)
	discoverArtelDaemon = func(_ string) (local.DaemonConnection, error) { return localtest.Daemon(t, srvDrift.URL), nil }
	out.Reset()
	errOut.Reset()
	if code := runTaskCmd([]string{
		"--root", repoDir, "--endpoint", srvDrift.URL, "--token-file", tokPath, "Drift goal",
	}, strings.NewReader("y\ny\n"), &out, &errOut); code != 1 {
		t.Fatalf("expected exit 1 when binding advances v1->v2 between attach and readiness, got %d stdout=%s stderr=%s", code, out.String(), errOut.String())
	}
	if fxDrift.smokeCalled != 0 || fxDrift.createCalled != 0 {
		t.Fatalf("expected 0 smoke and 0 create POST on attach->readiness binding drift, smoke=%d create=%d", fxDrift.smokeCalled, fxDrift.createCalled)
	}

	// Regression: interactive smoke sends expected_binding_version=1 and fails closed on 409 (0 create POST).
	fxSmoke409 := &runRevmuxFixture{
		projID:        uuid.NewV4().String(),
		repoDir:       repoDir,
		bindingSrc:    app.BindingSourceNone,
		smokeConflict: true,
		catalog:       fx.catalog,
	}
	srvSmoke409 := localtest.NewServer(t, fxSmoke409.handler())
	t.Cleanup(srvSmoke409.Close)
	discoverArtelDaemon = func(_ string) (local.DaemonConnection, error) { return localtest.Daemon(t, srvSmoke409.URL), nil }
	out.Reset()
	errOut.Reset()
	if code := runTaskCmd([]string{
		"--root", repoDir, "--endpoint", srvSmoke409.URL, "--token-file", tokPath, "Smoke conflict goal",
	}, strings.NewReader("y\ny\n"), &out, &errOut); code != 1 {
		t.Fatalf("expected exit 1 on 409 smoke binding drift, got %d stdout=%s stderr=%s", code, out.String(), errOut.String())
	}
	if fxSmoke409.smokeCalled != 1 || fxSmoke409.lastSmokeBody["expected_binding_version"] != float64(1) || fxSmoke409.createCalled != 0 {
		t.Fatalf("expected smoke POST with expected_binding_version=1 and 0 create POST, smoke=%d body=%+v create=%d",
			fxSmoke409.smokeCalled, fxSmoke409.lastSmokeBody, fxSmoke409.createCalled)
	}
}

func TestArtelRunMultiReviewFailClosedUpgradeExistingAndBoundConflictGuards(t *testing.T) {
	t.Setenv("XDG_DATA_HOME", t.TempDir())
	repoDir, _ := initTempGitRepoForArtelTest(t)
	tokPath, _ := writePrivateOwnerToken(t)
	projID := uuid.NewV4().String()

	// Multiple review profiles without --review must fail closed (0 POST).
	fxMulti := &runRevmuxFixture{
		projID:     projID,
		repoDir:    repoDir,
		bindingSrc: app.BindingSourceNone,
		catalog: app.ACPProfileCatalogResponse{
			ACPConfigLoaded: true,
			Profiles:        []acp.SafeRoleProfileSummary{{Name: "dev-pi", Version: strings.Repeat("a", 64)}},
			ReviewProfiles: []acp.SafeReviewProfileSummary{
				{Name: "rev-a", Version: strings.Repeat("b", 64)},
				{Name: "rev-b", Version: strings.Repeat("c", 64)},
			},
		},
	}
	srvMulti := localtest.NewServer(t, fxMulti.handler())
	t.Cleanup(srvMulti.Close)
	origDiscover := discoverArtelDaemon
	t.Cleanup(func() { discoverArtelDaemon = origDiscover })
	discoverArtelDaemon = func(_ string) (local.DaemonConnection, error) { return localtest.Daemon(t, srvMulti.URL), nil }
	var out, errOut bytes.Buffer
	if code := runTaskCmd([]string{"--root", repoDir, "--endpoint", srvMulti.URL, "--token-file", tokPath, "Goal"}, strings.NewReader("y\n"), &out, &errOut); code != 1 {
		t.Fatalf("expected fail-closed exit 1 on ambiguous revmux profiles, got %d", code)
	}
	if fxMulti.lastAttach != nil || fxMulti.createCalled != 0 || !strings.Contains(errOut.String(), "--review NAME") {
		t.Fatalf("expected 0 POST and --review hint, attach=%+v creates=%d stderr=%s", fxMulti.lastAttach, fxMulti.createCalled, errOut.String())
	}

	// Already-bound project without mandatory revmux: warns BEFORE create, and rejects conflicting flags (0 POST).
	fxBound := &runRevmuxFixture{
		projID:     projID,
		repoDir:    repoDir,
		existing:   &app.ProjectSummary{ID: projID, Name: "demo", RootPath: repoDir, ReviewMode: domain.ReviewModeCoordinator, Version: 1},
		bindingSrc: app.BindingSourceDurable,
		bindingVer: 1,
		reviewMode: domain.ReviewModeCoordinator,
	}
	srvBound := localtest.NewServer(t, fxBound.handler())
	t.Cleanup(srvBound.Close)
	discoverArtelDaemon = func(_ string) (local.DaemonConnection, error) { return localtest.Daemon(t, srvBound.URL), nil }

	out.Reset()
	errOut.Reset()
	if code := runTaskCmd([]string{"--root", repoDir, "--endpoint", srvBound.URL, "--token-file", tokPath, "--review-mode", "revmux", "Goal"}, nil, &out, &errOut); code != 1 {
		t.Fatalf("expected exit 1 on conflicting --review-mode for bound project, got %d", code)
	}
	if fxBound.createCalled != 0 || !strings.Contains(errOut.String(), "update-binding") {
		t.Fatalf("expected 0 POST and update-binding hint, creates=%d stderr=%s", fxBound.createCalled, errOut.String())
	}

	out.Reset()
	errOut.Reset()
	if code := runTaskCmd([]string{"--root", repoDir, "--endpoint", srvBound.URL, "--token-file", tokPath, "Goal"}, nil, &out, &errOut); code != 0 {
		t.Fatalf("expected exit 0 on bound coordinator project without conflicting flags, got %d stderr=%s", code, errOut.String())
	}
	if fxBound.createCalled != 1 || !strings.Contains(errOut.String(), "без обязательного revmux") || !strings.Contains(errOut.String(), "update-binding") {
		t.Fatalf("expected warning with update-binding hint before create, creates=%d stderr=%s", fxBound.createCalled, errOut.String())
	}

	// Recovery hint for upgrade_review_mode MUST include BOTH --review-mode revmux and --upgrade-review-mode.
	var hintBuf bytes.Buffer
	revMode := domain.ReviewModeRevmux
	printAttachRecoveryHint(&hintBuf, uuid.NewV4().String(), app.AttachProjectRequest{
		ProjectID:              projID,
		ExpectedProjectVersion: 1,
		RootPath:               repoDir,
		ReviewMode:             &revMode,
		UpgradeReviewMode:      true,
		Developer:              app.AttachProfileSelection{Name: "dev-pi", Version: strings.Repeat("a", 64)},
		Review:                 &app.AttachProfileSelection{Name: "revmux-default", Version: strings.Repeat("b", 64)},
	}, "https://127.0.0.1:7331", tokPath)
	hint := hintBuf.String()
	if !strings.Contains(hint, "--review-mode 'revmux'") || !strings.Contains(hint, "--upgrade-review-mode") {
		t.Fatalf("expected recovery hint to preserve both --review-mode revmux and --upgrade-review-mode, got:\n%s", hint)
	}

	// Verify fresh create pinned expected_project_version and expected_binding_version.
	if fxBound.lastCreateBody["expected_project_version"] != float64(1) || fxBound.lastCreateBody["expected_binding_version"] != float64(1) {
		t.Fatalf("expected create POST to pin project/binding versions, got %+v", fxBound.lastCreateBody)
	}
	assertArtelRunRecoveryConflictGuardsAndFlags(t, fxBound, srvBound.URL, projID, tokPath)
}

func assertArtelRunRecoveryConflictGuardsAndFlags(t *testing.T, fxBound *runRevmuxFixture, endpoint, projID, tokPath string) {
	t.Helper()
	var out, errOut bytes.Buffer

	// Recovery replay without a committed receipt MUST enforce bound-project flag conflict guards (0 POST).
	headSHA := strings.Repeat("a", 40)
	uncommittedKey := uuid.NewV4().String()
	fxBound.createCalled = 0
	if code := runTaskCmd([]string{
		"--request-id", uncommittedKey, "--project-id", projID, "--expected-head", headSHA,
		"--review-mode", "revmux",
		"--endpoint", endpoint, "--token-file", tokPath, "Goal",
	}, nil, &out, &errOut); code != 1 {
		t.Fatalf("expected exit 1 for uncommitted recovery with conflicting --review-mode, got %d stdout=%s stderr=%s", code, out.String(), errOut.String())
	}
	if fxBound.createCalled != 0 || !strings.Contains(errOut.String(), "update-binding") {
		t.Fatalf("expected 0 POST on uncommitted recovery conflict, creates=%d stderr=%s", fxBound.createCalled, errOut.String())
	}

	// Recovery replay WITH a committed receipt succeeds unconditionally even if flags differ from current policy.
	committedKey := uuid.NewV4().String()
	fxBound.receipts = map[string]bool{committedKey: true}
	out.Reset()
	errOut.Reset()
	if code := runTaskCmd([]string{
		"--request-id", committedKey, "--project-id", projID, "--expected-head", headSHA,
		"--review-mode", "revmux",
		"--endpoint", endpoint, "--token-file", tokPath, "Goal",
	}, nil, &out, &errOut); code != 0 {
		t.Fatalf("expected exit 0 for committed receipt replay, got %d stderr=%s", code, errOut.String())
	}
	if fxBound.createCalled != 1 {
		t.Fatalf("expected 1 replay POST for committed receipt, got %d", fxBound.createCalled)
	}

	// Recovery hint flags preserve explicit policy/profile selections and pinned versions.
	recFlags := strings.Join(buildRunRecoveryFlags(runTaskOptions{
		team:            true,
		hasReviewPolicy: true,
		reviewPolicy:    domain.RequestReviewPolicyMVP,
		hasReviewMode:   true,
		reviewMode:      "revmux",
		review:          "revmux-default",
		deliveryChecks:  "go-checks",
		endpoint:        endpoint,
		tokenFile:       tokPath,
	}, uncommittedKey, projID, headSHA, 2, 3), " ")
	for _, want := range []string{
		"--team", "--review-policy 'mvp'", "--review-mode 'revmux'", "--review 'revmux-default'",
		"--delivery-checks 'go-checks'", "--expected-project-version 2", "--expected-binding-version 3",
		"--endpoint", "--token-file",
	} {
		if !strings.Contains(recFlags, want) {
			t.Fatalf("buildRunRecoveryFlags missing %q:\n%s", want, recFlags)
		}
	}

	// --review-policy mvp must fail closed without --team (direct mode uses review_flow_v1).
	var pOut, pErr bytes.Buffer
	if code := runTaskCmd([]string{"--review-policy", "mvp", "Goal without team"}, nil, &pOut, &pErr); code != 2 {
		t.Fatalf("expected exit 2 for --review-policy mvp without --team, got %d stderr=%s", code, pErr.String())
	}
}
