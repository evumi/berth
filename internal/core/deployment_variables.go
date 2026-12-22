package core

import (
	"regexp"
	"strconv"
	"strings"
)

// VarKeyRe matches valid user environment variable names (letters, digits, underscore, dot,
// hyphen; up to 128 bytes). Dotted/dashed keys are omitted from build secrets (ResolveBuild).
var VarKeyRe = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_.-]{0,127}$`)

// VarKeyErrMessage is the shared validation error message for invalid variable keys.
const VarKeyErrMessage = "key must start with a letter or _ and contain only letters, digits, _, . or -"

// ValidVarKey reports whether key is a valid environment variable name.
func ValidVarKey(key string) bool { return VarKeyRe.MatchString(key) }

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

// PerDeployVariable reports the metadata that differs in every deployment of the same service
// and environment. Installing dependencies does not depend on it, so it must not decide whether
// the install layer of a build is reused; the build step itself still runs in every deployment.
func PerDeployVariable(key string) bool {
	return key == "BERTH_DEPLOYMENT_ID" || key == "BERTH_GIT_COMMIT_SHA"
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

// domainBefore orders domains by earliest (CreatedAt, ID, Hostname) so publicURLs and
// PublicHostname produce the exact same host regardless of the SQL query's ORDER BY
// (OrgStore.Domains sorts by created_at,id; SystemStore.AllDomains sorts by hostname).
func domainBefore(a, b Domain) bool {
	if !a.CreatedAt.Equal(b.CreatedAt) {
		return a.CreatedAt.Before(b.CreatedAt)
	}
	if a.ID != b.ID {
		return a.ID < b.ID
	}
	return false
}

// publicURLs picks the service's public URL in an environment (the earliest custom domain first,
// else the earliest generated one) and its preview URL (the earliest generated one first).
// Both are empty without a domain.
func publicURLs(s *Service, envID string, domains []Domain) (public, preview string) {
	return selectPublicURLs(s, envID, domains, false)
}

func selectPublicURLs(s *Service, envID string, domains []Domain, concreteOnly bool) (public, preview string) {
	var first, custom, generated Domain
	haveFirst, haveCustom, haveGen := false, false, false
	for _, d := range domains {
		if d.ServiceID != s.ID || d.EnvironmentID != envID || d.Hostname == "" {
			continue
		}
		if concreteOnly && strings.Contains(d.Hostname, "*") {
			continue
		}
		if !haveFirst || domainBefore(d, first) {
			first, haveFirst = d, true
		}
		if !d.Generated && (!haveCustom || domainBefore(d, custom)) {
			custom, haveCustom = d, true
		}
		if d.Generated && (!haveGen || domainBefore(d, generated)) {
			generated, haveGen = d, true
		}
	}
	if haveCustom {
		public = "https://" + custom.Hostname
	} else if haveFirst {
		public = "https://" + first.Hostname
	}
	if haveGen {
		preview = "https://" + generated.Hostname
	} else if haveFirst {
		preview = "https://" + first.Hostname
	}
	return public, preview
}

// PublicHostname is the concrete host of BERTH_PUBLIC_URL for s in the environment: what the app
// is told its public name is, and so what a Host-validating app expects. Wildcard domains are
// skipped so they never shadow concrete custom or generated domains. Empty for a service that is
// not public or has no concrete domain there.
func PublicHostname(s *Service, envID string, domains []Domain) string {
	if !s.Public {
		return ""
	}
	public, _ := selectPublicURLs(s, envID, domains, true)
	return strings.TrimPrefix(public, "https://")
}
