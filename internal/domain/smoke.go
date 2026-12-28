package domain

// ProjectSmokeDiagnosis classifies the privacy-safe outcome of an explicit
// opt-in live adapter smoke check.
type ProjectSmokeDiagnosis string

const (
	SmokeDiagnosisOK               ProjectSmokeDiagnosis = "ok"
	SmokeDiagnosisAuthMissing      ProjectSmokeDiagnosis = "auth_missing"
	SmokeDiagnosisProxyError       ProjectSmokeDiagnosis = "proxy_error"
	SmokeDiagnosisModelUnavailable ProjectSmokeDiagnosis = "model_unavailable"
	SmokeDiagnosisMCPBlocked       ProjectSmokeDiagnosis = "mcp_blocked"
	SmokeDiagnosisAdapterCrash     ProjectSmokeDiagnosis = "adapter_crash"
	SmokeDiagnosisTimeout          ProjectSmokeDiagnosis = "timeout"
	SmokeDiagnosisConfigError      ProjectSmokeDiagnosis = "config_error"
	SmokeDiagnosisUnknownError     ProjectSmokeDiagnosis = "unknown_error"
)

// ProjectSmokeReport is the sanitized, path-free and secret-free JSON report
// returned by POST /v1/projects/{id}/smoke.
type ProjectSmokeReport struct {
	ProjectID      string                `json:"project_id"`
	Role           string                `json:"role"`
	ProfileName    string                `json:"profile_name,omitempty"`
	ProfileVersion string                `json:"profile_version,omitempty"`
	AdapterName    string                `json:"adapter_name,omitempty"`
	AdapterVersion string                `json:"adapter_version,omitempty"`
	Transport      string                `json:"transport"`
	OK             bool                  `json:"ok"`
	Diagnosis      ProjectSmokeDiagnosis `json:"diagnosis"`
	MCPVerified    bool                  `json:"mcp_verified"`
	DurationMS     int64                 `json:"duration_ms"`
	Message        string                `json:"message"`
	NextAction     string                `json:"next_action,omitempty"`
}
