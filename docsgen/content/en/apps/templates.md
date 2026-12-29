---
nav: Deploy apps from templates
summary: Install common open source apps from ready-made templates. How to find one, fill in its settings, preview, install and deploy it, and how to install a template of your own
---
# Deploy apps from templates

A template is an open source app that is already set up, such as a password manager, monitoring or notes. You do not have to find images or write configuration. Fill in a few settings, and any database it needs is created with it.

Browse what is available on the [templates page](/templates).

```diagram:sequence
title: From a template to a working site
actors: You | Berth panel | Server
You -> Berth panel: Choose a template, fill it in
Berth panel --> You: Show what will be created
You -> Berth panel: Confirm
Berth panel -> Berth panel: Create services, databases
You -> Berth panel: Select Deploy
Berth panel -> Server: Download images and start
Server --> You: Open the address and use it
note: Most templates need one more step after installing: Deploy
```

## Install in the console {#console}

1. Open a project and choose **Start from a template** in the menu for adding things.
2. Find the app you want and select **Use**.
3. Fill in the settings. Those marked as generated can stay empty.
4. Preview what will be created, then create it.
5. Back on the project page, select **Deploy** for each service. If there is a database, deploy it first.

## Install from the command line {#cli}

This example installs the password manager Vaultwarden. Set the organization and project first so you do not have to repeat them:

```bash
export BERTH_ORG=org_example
export BERTH_PROJECT=prj_example
```

### 1. Find the template

List the ID and name of every template:

```bash
berth template list | jq -r '.items[] | "\(.id)\t\(.name)"'
```

`jq` is a small tool for JSON. Without it, run `berth template list` to see everything.

### 2. See what it asks for

```bash
berth template list | jq '.items[] | select(.id == "vaultwarden") | .variables'
```

For each entry:

| Field | Meaning |
|---|---|
| `key` | The setting's name, used when you install |
| `description` | What it is for |
| `required` | `true` means you must fill it in |
| `default` | The value used if you leave it out |
| `generate` | If present, a value such as a password is generated when you leave it out |

### 3. Preview

With `--dry-run 1` you only see what would be created. Nothing is created:

```bash
berth project install-template --template vaultwarden \
  --variables '{"SIGNUPS_ALLOWED":"true"}' --dry-run 1
```

Put every value in `--variables` in quotes, including `true` and numbers. Leave the flag out if there is nothing to fill in.

### 4. Install

Run it again without `--dry-run 1`:

```bash
berth project install-template --template vaultwarden \
  --variables '{"SIGNUPS_ALLOWED":"true"}'
```

`services` in the result lists the new services. Note the `id`. Have a look at `warnings` if it is not empty.

**Every run installs another copy**, so do not repeat it.

Do not type passwords into the command, because they stay in your terminal's history. Put them in a file and read it with `--data-file`:

```json
{
  "variables": { "ADMIN_TOKEN": "your password" }
}
```

```bash
berth project install-template --template vaultwarden --data-file vaultwarden.json
```

### 5. Deploy

Find the ID of the production environment, then deploy:

```bash
berth environment list --table
berth deploy --service svc_example --env env_example --wait
```

If the template comes with a database, deploy the database first and then the app.

Templates whose `kind` is `git`, such as `blog`, do not need this step. They start deploying as soon as they are installed.

## Use a database you already have {#databases}

Some templates can use a database from your project instead of creating one. Check whether yours can:

```bash
berth template list | jq '.items[] | select(.id == "TEMPLATE_ID") | .databases'
```

`bind` is `either` when you can choose, `existing` when you must use one you have, and `new` when it always creates one.

If you can choose, use the value of `env_prefix` as the name and give the database's service ID. For example, when `env_prefix` is `DB`:

```bash
berth project install-template --template my-app \
  --databases '{"DB":{"mode":"existing","service_id":"svc_database"}}'
```

With an existing PostgreSQL, Berth creates a separate database and account for this app, so its data does not mix with that of other apps.

## See generated passwords {#passwords}

Open the service's variables in the console, or run:

```bash
berth variable list --env env_example --table
berth variable reveal --env env_example --variable var_example
```

The second command needs the `secrets:reveal` permission. Sign in with `--scopes secrets:reveal`.

## Install your own template {#custom}

A platform administrator can install a template that is not in the catalog. Write a YAML file that uses Docker Compose syntax inside:

```yaml
id: whoami
name: Whoami
category: development
website: https://github.com/traefik/whoami
description:
  en: Prints information about the request.
  zh: 显示请求信息的小工具。
variables:
  - key: GREETING
    description:
      en: Text shown on the page.
      zh: 显示在页面上的文字。
    default: "hello"
compose: |
  services:
    whoami:
      image: traefik/whoami:v1.11.0
      ports: ["80"]
      environment:
        WHOAMI_NAME: ${GREETING}
```

Preview it, then install it:

```bash
berth login --scopes platform:admin
berth project install-custom-template --template-file whoami.yaml --dry-run 1
berth project install-custom-template --template-file whoami.yaml
```

- Give images a version. `latest` is not accepted.
- `${GREETING}` is replaced with the value from `variables`.
- To generate a password, use `generate: password` instead of `default`.
- A misspelled field is an error, and nothing is half-installed. The whole request can be up to 256 KB.

If you already have a `docker-compose.yml` and only want to import it once, you do not need a template. Use [`berth project compose`](/docs/commands/project-compose).

## If something goes wrong {#troubleshooting}

| What you see | What to do |
|---|---|
| A setting is missing | It is required. Add it to `--variables` |
| A setting is unknown | The name is wrong. Compare it with `key` from step 2 |
| It is installed but does not open | It is probably not deployed yet. See step 5 |
| The image cannot be pulled | For a private image, an organization owner chooses the credential with `--registry-credentials` |
| You may not install your own template | You need a platform administrator account, signed in with `--scopes platform:admin` |

## All commands {#commands}

| Command | What it does |
|---|---|
| [`berth template list`](/docs/commands/template-list) | List templates |
| [`berth project install-template`](/docs/commands/project-install-template) | Install a template from the catalog |
| [`berth project install-custom-template`](/docs/commands/project-install-custom-template) | Install a template of your own |

Sandboxes have templates too, but those are something else. See [sandbox templates](/docs/apps/sandboxes#templates).
