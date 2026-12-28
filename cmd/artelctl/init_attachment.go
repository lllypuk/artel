package main

import (
	"context"
	"errors"
	"net/http"
	"os"
	"path/filepath"

	"github.com/lllypuk/artel/internal/app"
	"github.com/lllypuk/artel/internal/domain"
	"github.com/lllypuk/artel/internal/local"
)

// A caller-supplied UUID can also be the first submission. Only an existing
// receipt authorizes recovery of previously computed defaults.
func lookupInitAttachment(opts initCLIOptions, connection local.DaemonConnection, token string) (*domain.ProjectAttachmentReceipt, error) {
	var history struct {
		RequestID string                           `json:"request_id"`
		Receipt   *domain.ProjectAttachmentReceipt `json:"receipt"`
	}
	if _, err := doPinnedProjectRequest(connection, token, http.MethodGet, "/v1/projects/attach", opts.requestID, projectDefaultClientTimeout, nil, &history); err != nil {
		return nil, errors.New(initAttachError(err, opts.requestID))
	}
	if history.RequestID != opts.requestID || (history.Receipt != nil && !validProjectAttachmentReceipt(*history.Receipt)) {
		return nil, errors.New("invalid attachment history for --request-id " + opts.requestID)
	}
	return history.Receipt, nil
}

// When listing projects failed, a fresh --project still needs the registered
// workspace. In particular, never inherit Git pins from the invoking directory.
func inspectInitProjectByID(ctx context.Context, opts initCLIOptions, env *initEnvironment) error {
	token, err := loadOwnerProjectToken(opts.tokenPath)
	if err != nil {
		return err
	}
	var report app.ProjectReadinessReport
	if _, err := doPinnedProjectRequest(env.connection, token, http.MethodGet, "/v1/projects/"+opts.projectID+"/readiness", "", projectReadinessClientTimeout, nil, &report); err != nil {
		return errors.New(formatProjectError(err, "", true))
	}
	if !validProjectReadinessReport(opts.projectID, report) || report.Project.Archived {
		return errors.New("cannot verify active project for attachment")
	}
	if !opts.hasRoot {
		opts.root = report.Project.RootPath
		probeWorkspaceAndDependents(ctx, opts, env)
	}
	env.currentProject = &initCurrentProjectInfo{Project: report.Project, Configured: &report.Configured, BindingSource: report.Configured.BindingSource, Attached: report.Configured.ACPProjectConfigured || report.Configured.BindingSource == app.BindingSourceDurableInvalid}
	env.currentReadiness = &report
	return nil
}

func resolveLiveAttachWorkspace(opts initCLIOptions, env *initEnvironment, saved *domain.ProjectAttachmentReceipt) (liveAttachWorkspaceIdentity, error) {
	projectOnly := opts.projectID != "" && !opts.hasRoot
	if saved != nil {
		ws := liveAttachWorkspaceIdentity{
			headRevision:  saved.HeadRevision,
			repoCommonDir: saved.Binding.RepoCommonDir,
			objectFormat:  saved.Binding.ObjectFormat,
		}
		if !projectOnly {
			root, err := replayInitRoot(opts, env.workspace, saved.Binding.CanonicalRoot)
			if err != nil {
				return liveAttachWorkspaceIdentity{}, err
			}
			ws.rootPath = root
		}
		return ws, nil
	}
	probe := env.workspace
	if !probe.GitRepository || probe.GitRoot == "" || !probe.HeadPresent || probe.HeadRevision == "" || probe.RepoCommonDir == "" || probe.ObjectFormat == "" {
		return liveAttachWorkspaceIdentity{}, errors.New("cannot verify Git root, committed HEAD and repository identity for attachment")
	}
	ws := liveAttachWorkspaceIdentity{rootPath: probe.GitRoot, headRevision: probe.HeadRevision, repoCommonDir: probe.RepoCommonDir, objectFormat: probe.ObjectFormat}
	if opts.projectID != "" {
		if env.currentProject == nil || env.currentProject.Project.ID != opts.projectID || env.currentProject.Project.RootPath != probe.GitRoot {
			return liveAttachWorkspaceIdentity{}, errors.New("cannot verify registered project checkout")
		}
		if projectOnly {
			ws.rootPath = ""
		}
	}
	return ws, nil
}

// Missing paths may only recover the exact saved root, never the first project
// registered on a Git ancestor. The POST is forced into replay-only mode.
func replayInitRoot(opts initCLIOptions, probe initWorkspaceInfo, savedRoot string) (string, error) {
	if probe.GitRoot != "" {
		return probe.GitRoot, nil
	}
	if !opts.hasRoot {
		return "", errors.New("cannot identify the repository for this retry")
	}
	target, err := filepath.Abs(opts.root)
	if err != nil || local.CheckNoSymlinks(target) != nil {
		return "", errors.New("target directory must be a canonical path free of symlinks")
	}
	if !initPathWithin(savedRoot, target) {
		return "", errors.New("requested path outside original attachment")
	}
	if _, err = os.Lstat(target); !errors.Is(err, os.ErrNotExist) {
		return "", errors.New("cannot verify original attachment directory")
	}
	return savedRoot, nil
}

// Only fill defaults. The original selectors, explicit expectations and all
// other input still go through the daemon's exact payload-hash comparison.
func restoreInitDefaults(opts *initCLIOptions, binding domain.ProjectACPBinding) {
	restore := func(name, version *string, ref *domain.ProfileRef) {
		if ref == nil {
			return
		}
		if *name == "" {
			*name = ref.Name
		}
		if *name == ref.Name && *version == "" {
			*version = ref.Version
		}
	}
	if binding.Coordinator.Name == "" {
		if opts.coordinator == "" && opts.coordinatorVersion == "" {
			opts.directOnly = true
		}
	} else {
		restore(&opts.coordinator, &opts.coordinatorVersion, &binding.Coordinator)
	}
	restore(&opts.developer, &opts.developerVersion, &binding.Developer)
	restore(&opts.review, &opts.reviewVersion, binding.Review)
	if opts.research != "" {
		restore(&opts.research, &opts.researchVersion, binding.Research)
	}
	if opts.deliveryChecks != "" {
		restore(&opts.deliveryChecks, &opts.deliveryChecksVersion, binding.DeliveryChecks)
	}
}
