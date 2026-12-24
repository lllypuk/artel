package main

import (
	"encoding/json"
	"fmt"
	"io"
	"strings"
)

func formatInitReportOutput(asJSON bool, report initReport) (string, error) {
	if asJSON {
		encoded, err := json.Marshal(report)
		if err != nil {
			return "", fmt.Errorf("unable to encode init report: %w", err)
		}
		return string(encoded), nil
	}
	return formatInitText(report), nil
}

func renderInitReport(out, errOut io.Writer, asJSON bool, report initReport) int {
	rendered, err := formatInitReportOutput(asJSON, report)
	if err != nil {
		return initFail(errOut, 1, "unable to encode init report")
	}
	return printOutput(out, rendered)
}

func formatInitText(r initReport) string {
	var b strings.Builder
	fmt.Fprintf(&b, "Artel init (%s): %s\n", r.Mode, r.Status)
	fmt.Fprintf(&b, "Installation: artelctl=%s (%s) arteld=%v data_dir=%s acp_config=%s\n",
		r.Installation.ArtelctlVersion,
		nonEmptyOrNone(r.Installation.ArtelctlPath),
		r.Installation.ArteldOK,
		r.Installation.DataDir,
		r.Installation.ACPConfigPath,
	)

	if r.Workspace.GitRepository {
		fmt.Fprintf(&b, "Workspace: git_root=%s head=%s format=%s worktree_ok=%v\n",
			r.Workspace.GitRoot,
			nonEmptyOrNone(r.Workspace.HeadRevision),
			nonEmptyOrNone(r.Workspace.ObjectFormat),
			r.Workspace.WorktreeConstraintsOK,
		)
	} else {
		fmt.Fprintf(&b, "Workspace: path=%s git_repository=false\n", nonEmptyOrNone(r.Workspace.InputPath))
	}

	fmt.Fprintf(&b, "Daemon: state=%s endpoint=%s acp_config_loaded=%v\n",
		r.Daemon.State,
		nonEmptyOrNone(r.Daemon.Endpoint),
		r.Daemon.ACPConfigLoaded,
	)

	b.WriteString("Agents:\n")
	for _, a := range r.Agents {
		fmt.Fprintf(&b, "  - %s (%s): cli=%v adapter=%v acp_ready=%v native_sandbox=%v",
			a.DisplayName, a.ID, a.CLIInstalled, a.AdapterInstalled, a.ACPReady, a.NativeSandboxSupported)
		if len(a.MissingDependencies) > 0 {
			fmt.Fprintf(&b, " missing=[%s]", strings.Join(a.MissingDependencies, ", "))
		}
		b.WriteByte('\n')
	}

	fmt.Fprintf(&b, "Isolation: requested=%s native_default=%v landlock_opt_in=%v landlock_supported=%v\n",
		r.Isolation.RequestedMode, r.Isolation.NativeSandboxDefault, r.Isolation.LandlockOptIn, r.Isolation.LandlockSupported)

	fmt.Fprintf(&b, "Team (%s, %s): coordinator=%s developer=%s review_mode=%s max_concurrent=%d separate_sessions=%v\n",
		r.Team.Mode, r.Team.Source,
		nonEmptyOrNone(r.Team.Coordinator.ProfileName),
		nonEmptyOrNone(r.Team.Developer.ProfileName),
		r.Team.ReviewMode,
		r.Team.MaxConcurrentRequests,
		r.Team.SeparateSessionsEnforced,
	)

	if r.CurrentProject != nil {
		fmt.Fprintf(&b, "Current project: id=%s name=%s attached=%v binding=%s\n",
			r.CurrentProject.Project.ID, r.CurrentProject.Project.Name, r.CurrentProject.Attached, r.CurrentProject.BindingSource)
	}
	if r.Prepared != nil {
		fmt.Fprintf(&b, "Prepared (подготовлено): config=%s valid=%v changed=%v created=[%s] preserved=[%s]\n",
			r.Prepared.ACPConfigPath, r.Prepared.ConfigValid, r.Prepared.Changed,
			strings.Join(r.Prepared.CreatedProfiles, ", "),
			strings.Join(r.Prepared.PreservedProfiles, ", "),
		)
		if r.Prepared.ManualStartShell != "" {
			fmt.Fprintf(&b, "Manual start command: %s\n", r.Prepared.ManualStartShell)
		} else {
			b.WriteString("Manual start command: unavailable (no verified arteld binary outside repository or protected paths)\n")
		}
	}
	if r.Readiness != nil {
		fmt.Fprintf(&b, "Readiness: ready=%v workspace=%s acp=%s review=%s\n",
			r.Readiness.Ready, r.Readiness.Checks.Workspace.Status, r.Readiness.Checks.ACP.Status, r.Readiness.Checks.Review.Status)
	}
	if len(r.Blockers) > 0 {
		b.WriteString("Blockers:\n")
		for _, blk := range r.Blockers {
			fmt.Fprintf(&b, "  - [%s] %s\n", blk.Code, blk.Message)
		}
	}
	if len(r.MissingInputs) > 0 {
		b.WriteString("Missing inputs:\n")
		for _, m := range r.MissingInputs {
			fmt.Fprintf(&b, "  - %s: %s\n", m.Flag, m.Description)
		}
	}
	if len(r.Unverified) > 0 {
		b.WriteString("Unverified (separate from local readiness):\n")
		for _, u := range r.Unverified {
			fmt.Fprintf(&b, "  - [%s] %s\n", u.Code, u.Message)
		}
	}
	if len(r.NextSteps) > 0 {
		b.WriteString("Next steps:\n")
		for _, step := range r.NextSteps {
			fmt.Fprintf(&b, "  - %s\n", step)
		}
	}
	return strings.TrimRight(b.String(), "\n")
}

func nonEmptyOrNone(s string) string {
	if s == "" {
		return "none"
	}
	return s
}
