package core

import (
	"strconv"
	"strings"
)

// DeploymentVariable identifies public, platform-owned metadata, not capability credentials.
// Keep this explicit: BERTH_* also contains tokens and connection strings.
func DeploymentVariable(key string) bool {
	switch key {
	case "BERTH", "BERTH_ENV", "BERTH_ORG_ID", "BERTH_PROJECT_ID", "BERTH_DEPLOYMENT_ID",
		"BERTH_SERVICE", "BERTH_SERVICE_ID", "BERTH_ENVIRONMENT", "BERTH_ENVIRONMENT_ID",
		"BERTH_SERVICE_HOST", "BERTH_GIT_COMMIT_SHA", "BERTH_PR_NUMBER", "PR_NUMBER",
		"BERTH_PUBLIC_URL", "BERTH_PREVIEW_URL", "PREVIEW_URL", "BERTH_PROJECT_PRODUCTION_URL":
		return true
	}
	return false
}

// DeploymentVariables contains only non-secret metadata safe to expose to builds.
// The caller supplies domains loaded through the deployment's organization scope.
func DeploymentVariables(d *Deployment, s *Service, e *Environment, domains []Domain) map[string]string {
	vars := map[string]string{
		"BERTH": "1", "BERTH_ENV": string(e.Kind),
		"BERTH_ORG_ID": d.OrgID, "BERTH_PROJECT_ID": s.ProjectID,
		"BERTH_DEPLOYMENT_ID": d.ID,
		"BERTH_SERVICE":       s.Slug, "BERTH_SERVICE_ID": s.ID,
		"BERTH_ENVIRONMENT": e.Name, "BERTH_ENVIRONMENT_ID": e.ID,
	}
	if (s.Source.Type == SourceGit || s.Source.WorkerApp()) && d.CommitSHA != "" {
		vars["BERTH_GIT_COMMIT_SHA"] = d.CommitSHA
	}
	if e.Kind == EnvPreview && e.PRNumber > 0 {
		vars["BERTH_PR_NUMBER"] = strconv.Itoa(e.PRNumber)
		vars["PR_NUMBER"] = vars["BERTH_PR_NUMBER"]
	}
	if s.Public {
		public, preview := publicURLs(s, e.ID, domains)
		if public != "" {
			vars["BERTH_PUBLIC_URL"] = public
			if e.Kind == EnvProduction {
				vars["BERTH_PROJECT_PRODUCTION_URL"] = public
			}
			if e.Kind == EnvPreview {
				vars["BERTH_PREVIEW_URL"] = preview
				vars["PREVIEW_URL"] = preview
			}
		}
	}
	return vars
}

// publicURLs picks the service's public URL in an environment (a custom domain first, else the
// generated one) and its preview URL (the generated one first). Both are empty without a domain.
func publicURLs(s *Service, envID string, domains []Domain) (public, preview string) {
	first, custom, generated := "", "", ""
	for _, domain := range domains {
		if domain.ServiceID != s.ID || domain.EnvironmentID != envID || domain.Hostname == "" {
			continue
		}
		url := "https://" + domain.Hostname
		if first == "" {
			first = url
		}
		if !domain.Generated && custom == "" {
			custom = url
		}
		if domain.Generated && generated == "" {
			generated = url
		}
	}
	public, preview = custom, generated
	if public == "" {
		public = first
	}
	if preview == "" {
		preview = first
	}
	return public, preview
}

// PublicHostname is the host of BERTH_PUBLIC_URL for s in the environment: what the app is told
// its public name is, and so what a Host-validating app expects. Empty for a service that is not
// public or has no domain there.
func PublicHostname(s *Service, envID string, domains []Domain) string {
	if !s.Public {
		return ""
	}
	public, _ := publicURLs(s, envID, domains)
	host := strings.TrimPrefix(public, "https://")
	if strings.Contains(host, "*") {
		return "" // a wildcard pattern is not a Host a request carries
	}
	return host
}
