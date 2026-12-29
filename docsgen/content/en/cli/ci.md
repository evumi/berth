---
nav: Deploy from CI
summary: One command for GitHub, GitLab and Gitea pipelines
---
# Deploy from CI

Let your Git platform run the tests and Berth do the deployment. In a clone of the repository:

```bash
berth ci setup
```

The command recognizes the platform from the `origin` remote, finds the service that builds from this repository, and fills in the panel address and every ID. It shows a plan, and after you confirm it:

1. writes a pipeline that runs your tests and then deploys to production;
2. on GitHub, lets this repository and branch deploy without a stored token;
3. sets the service's production deployments to manual, if pushes deploy it today, so one push does not deploy twice. This needs an organization owner.

It never commits or pushes. Review the file, then push it. Until you do, pushes do not deploy to production. `--dry-run` prints the plan and the file and changes nothing.

You choose from a list only when several services use the repository, or none does. Uploaded static sites and image services do not record a repository, so they always need that choice, or `--org` and `--service`.

On GitHub, the pipeline uses the `evumi/berth-deploy` action. To write that workflow yourself or change what it does, see [GitHub Action](/docs/cli/action).

## Platforms {#platforms}

| Platform | File | Sign-in |
|---|---|---|
| GitHub | `.github/workflows/berth-deploy.yml` | [Deploy trust](/docs/commands/service-deploy-trust-create), no stored token |
| GitLab | `.gitlab-ci.yml`, or `.gitlab/berth-deploy.yml` to include when a pipeline exists | `BERTH_TOKEN` |
| Gitea | `.gitea/workflows/berth-deploy.yml` | `BERTH_TOKEN` |
| Forgejo, Codeberg | `.forgejo/workflows/berth-deploy.yml` | `BERTH_TOKEN` |

Deploy trusts work only for repositories on github.com. On GitHub Enterprise Server, add `--use-token` and save `BERTH_TOKEN`.

For `BERTH_TOKEN`, the command prints the line that creates a [machine token](/docs/commands/org-machine-token-create) limited to the project, and the settings page to save it on. On GitLab, mark the variable masked and protected.

GitLab and Gitea jobs download the Berth CLI at a fixed version. Its checksums are verified against the release signature when you run `ci setup` and are written into the file. Run the command again with `--force` to move to a newer version.

## What is deployed {#kinds}

| Service | Pipeline |
|---|---|
| Git repository, Git Worker | Tests, then Berth builds the tested commit |
| Static site without a repository | Tests and builds, then uploads the output directory (`--static-dir`) |
| Image | Tests, builds and pushes the image, then deploys its digest |

The panel accepts an image only from the repository the service already uses. For registries other than GitHub's and GitLab's own, save `REGISTRY_USERNAME` and `REGISTRY_PASSWORD` too.

## Tests {#tests}

The test command comes from `package.json`, `go.mod` or a `test:` target in the `Makefile`; `--test-command` replaces it. When nothing is found, the pipeline contains a step that fails until you fill it in, so untested commits are not deployed by accident. An existing GitLab pipeline keeps its own tests, and Berth deploys last, in the `.post` stage. A failed job stops it, except one with `allow_failure`; optional manual jobs are not waited for.

## Pull requests {#pull-requests}

These pipelines run only on the production branch. For preview environments, connect the repository in Berth, which asks for approval before it runs a fork's code.
