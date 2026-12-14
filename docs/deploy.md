# Deploy git-event-hub

A merge to `master` builds the hub image and commits its tag to `deploy/k8s/kustomization.yaml`. Argo CD syncs the K3s cluster `common-dev` (VTC dev server) from that file. This file is the operator runbook for the repository side of that pipeline. The manifests and the Secret key names are in `deploy/k8s/README.md`.

Cluster rules, Argo CD access and the cutover recipe: `operator-master/docs/k3s-services.md`. Skill: `operator-master/.claude/skills/deploy-git-event-hub/SKILL.md`.

Do not run `kubectl apply` on a live object that Argo CD owns, and do not `kubectl edit`: self-heal reverts it. Do not print a secret.

## Flow

1. A push to `master` starts CI (`.github/workflows/ci.yml`). A deploy starts only after that CI run finishes with success. A failed CI run does not deploy. A pull request does not deploy.
2. GitHub then starts `.github/workflows/deploy.yml` from the default branch. The jobs check out the commit that CI tested (`head_sha`). They accept that commit only when it is a push to `master` in this repository. The workflow checks `deploy/k8s/config/config.yaml` again, then builds.
3. Set a branch protection rule on `master` that requires the CI workflow. That rule is a GitHub setting. A person creates it. This repository does not set it. The rule must let `github-actions[bot]` push the tag commit to `master` (step 5).
4. The build job builds `apps/server/Dockerfile` for `linux/amd64` and pushes `ghcr.io/kevinle128/git-event-hub:<short-sha>`. The tag is the first 7 characters of the commit. The workflow does not push `latest`.
5. The deploy job checks out the tip of `master`, sets `newTag` in `deploy/k8s/kustomization.yaml` and pushes the commit `chore(deploy): set image tag to <sha> [skip ci]`. The `[skip ci]` marker stops another run.
6. Argo CD polls about every 3 minutes, applies the change and rolls the pod (`Recreate`). The migrations run at start.
7. Run the workflow by hand (`workflow_dispatch`) for a commit that CI already passed, or for a rollback: `gh workflow run deploy.yml --repo kevinle128/git-event-hub -f ref=<sha>`. A manual run checks the config first and does not wait for a new CI run.

To ask Argo CD for a sync at once, see `docs/k3s-services.md` in operator-master.

## Secret

The Secret `git-event-hub-env` in the namespace `git-event-hub` is created by hand from the OMB Vault. The key names are in `deploy/k8s/README.md`. The workflow never writes it. The two `OMB_*_EVENT_SECRET` values must equal the OMB Vault secrets of the connectors (`GITHUB_EVENT_HUB_SECRET` and `GITLAB_EVENT_HUB_SECRET` by default).

## Config change

Edit `deploy/k8s/config/config.yaml` (subscribers, sinks, `repos` globs, bot accounts) and merge to `master`. Argo CD updates the ConfigMap, the kubelet updates the mounted file, and the hub reloads it within seconds. No restart is needed, except for `server`, `database` and `log`, and for a changed environment variable.

`*` in a `repos` glob does not match `/`. A GitLab project in a subgroup needs a longer glob.

## Funnel and webhook URLs

Funnel on the VTC dev server uses port 8443. It removes the path prefix, then forwards the request. The hub has the prefix `/git-event-hub`. Do not use the prefix `/hooks`: after Funnel removes `/hooks`, the hub would see `/github` instead of `/hooks/github`.

| Item | Value |
|---|---|
| Funnel public URL | `https://vtc.taildae6a9.ts.net:8443/git-event-hub` |
| Forward to | `http://100.88.18.71:8099` (the `hostPort` of the hub pod on the tailnet address of the node) |
| GitHub App webhook URL | `https://vtc.taildae6a9.ts.net:8443/git-event-hub/hooks/github` |
| GitLab group webhook URL | `https://vtc.taildae6a9.ts.net:8443/git-event-hub/hooks/gitlab` |
| In cluster | `http://hub.git-event-hub.svc.cluster.local:8080` |

`hostPort` does not answer on `127.0.0.1`, so Funnel must point at the tailnet address. Use `tailscale funnel --bg --https=8443 --set-path=/git-event-hub <target>`, never `tailscale serve` on that port.

Funnel also exposes `/healthz`, `/metrics` and `/api/*` through the same public prefix. `HUB_API_TOKEN` must be a long random value. `/api/*` and `/metrics` refuse every request when it is empty, and a weak value is public. In-cluster callers use the Service, not Funnel.

The hub sends events to OpenMausBot at `https://minis-mac-mini.taildae6a9.ts.net:8451/events/github-event` and `.../events/gitlab-event`. The pod must be able to open those URLs on the tailnet. If it cannot, set `hostNetwork: true` and `dnsPolicy: ClusterFirstWithHostNet` on the hub pod (as GoClaw does) and test again.

## Cutover from Komodo (one time)

The two hubs deliver every event twice when they run together. Stop the Komodo stack before the K3s hub starts. Do these steps in one window:

1. Create the namespace and the Secret. Apply only `postgres.yaml` by hand. Do not apply the Argo CD Application yet: with self-heal it starts the hub at once.
2. Test pod reach to the OMB URLs from a debug pod (above).
3. Stop the Komodo stack `git-event-hub`. Do not remove it. Take a final `pg_dump -Fc` of its database. Restore it with `pg_restore` into the empty K3s Postgres (no hub has run, so no migration collides).
4. Apply `hub.yaml` and the ConfigMap, and check `/healthz`.
5. Point Funnel `:8443/git-event-hub` at `http://100.88.18.71:8099`.
6. Apply `argocd-application.yaml` last.
7. Check: `/healthz` through the Service and through Funnel; `GET /api/events?limit=5` shows the restored events; a real event is delivered to OMB (`GET /api/deliveries` shows `acked`); a GitHub or GitLab test hook through Funnel gets 2xx.

Rollback of the cutover: scale the K3s hub to 0, start the Komodo stack, and point Funnel back to `127.0.0.1:8099`. The Komodo data volume stays until the team agrees to remove it. GitHub and GitLab retry events that arrive in the window, and OMB dedupes by event id. `deploy/komodo/` stays in this repository for that window.

## Roll back

Revert the `newTag` commit on `master`; Argo CD rolls back. For a quick rollback, run the workflow by hand with `-f ref=<sha>` of an older commit that CI passed. Every short-sha tag stays in GHCR. A rollback to an older image does not undo a migration; restore a dump when a newer migration ran.

## Postgres backup

The CronJob `postgres-backup` writes a daily dump (`pg_dump -Fc`) to the PVC `hub-backups` and keeps the newest 7. Back up by hand before a deploy that adds a migration. Run a Job from the CronJob (`kubectl -n git-event-hub create job --from=cronjob/postgres-backup pre-migrate`) and wait until it completes. A code-only deploy needs no backup.

## Steps that need a human

- Create the GitHub App, install it, and store the webhook secret in the OMB Vault.
- Create the GitLab group webhook and store the token in the OMB Vault.
- Create the Secret `git-event-hub-env` from the Vault values.
- Apply the Argo CD Application (cutover step 6).
- Create or repoint the Funnel route.
- Confirm the subscriber list, the bot accounts and the `repos` globs in `deploy/k8s/config/config.yaml`.
- On GitHub, require the CI workflow in the branch protection rule for `master` and let `github-actions[bot]` push the tag commit.
- Make the GHCR package public, or add an image pull Secret.
