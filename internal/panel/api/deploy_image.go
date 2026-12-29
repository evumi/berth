package api

import (
	"regexp"
	"strings"

	"github.com/evumi/berth/internal/core"
)

var fullSHARe = regexp.MustCompile(`^[0-9a-f]{40}$`)

// digestImage validates mode "image": a digest of the repository the service already uses.
// The request can therefore pick a version but never another repository, and the service's
// registry credential is only ever sent where its owner configured it.
func (s *server) digestImage(svc *core.Service, env *core.Environment, req createDeploymentReq) (string, error) {
	if env.PRNumber != 0 {
		return "", invalid("mode", `pull request previews deploy their approved commit; mode "image" is not available there`)
	}
	repo, digest, ok := strings.Cut(req.Image, "@")
	if !ok || !core.ValidImageRef(req.Image) || imageRepository(repo) != repo {
		return "", invalid("image", "image must be repository@sha256:<digest>, without a tag")
	}
	configured := ""
	switch {
	case svc.Platform != "" || svc.Kind == core.ServiceKindStatic:
	case svc.Source.Type == core.SourceImage:
		configured = imageRepository(svc.Source.Image)
	case svc.Source.Type == core.SourceGit && svc.Build.Remote():
		configured = svc.Build.Actions.ImageRepository
		// Commit statuses, resume and "is this commit deployed" all read the commit.
		if req.Ref == "" {
			return "", invalid("ref", "name the commit the image was built from")
		}
	case svc.Source.Type == core.SourceGit:
		return "", invalid("mode", "this Git service has no image repository; set its build executor to GitHub Actions first")
	}
	if configured == "" {
		return "", invalid("mode", `only image services and Git services built by GitHub Actions accept mode "image"`)
	}
	if req.Ref != "" && !fullSHARe.MatchString(req.Ref) {
		return "", invalid("ref", "ref must be the full commit SHA (40 lowercase hex characters)")
	}
	if canonicalRepository(repo) != canonicalRepository(configured) {
		return "", invalid("image", "image must be a digest of this service's repository, "+configured)
	}
	image := configured + "@" + digest
	addr := ""
	if s.d.RegistryAddr != nil {
		addr = s.d.RegistryAddr()
	}
	if reservedImage(image, addr) {
		return "", invalid("image", "this image name is reserved for images Berth builds")
	}
	return image, nil
}

// imageRepository is ref without its tag and digest.
func imageRepository(ref string) string {
	ref, _, _ = strings.Cut(ref, "@")
	if i := strings.LastIndex(ref, ":"); i > strings.LastIndex(ref, "/") {
		return ref[:i]
	}
	return ref
}

// canonicalRepository makes the spellings of one repository equal: "nginx",
// "docker.io/nginx" and "docker.io/library/nginx".
func canonicalRepository(repo string) string {
	host, ok := core.ImageRegistryHost(repo)
	path := repo
	if ok {
		path = strings.TrimPrefix(repo, host+"/")
		host = strings.ToLower(host)
	}
	if !ok || host == "index.docker.io" || host == "registry-1.docker.io" {
		host = "docker.io"
	}
	if host == "docker.io" && !strings.Contains(path, "/") {
		path = "library/" + path
	}
	return host + "/" + path
}
