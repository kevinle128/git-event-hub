# Deploy git-event-hub

A merge to `master` builds the hub image and commits its tag to `deploy/k8s/kustomization.yaml`. Argo CD syncs the K3s cluster `common-dev` (VTC dev server) from that file. This file is the operator runbook for the repository side of that pipeline. The manifests and the Secret key names are in `deploy/k8s/README.md`.

Cluster rules, Argo CD access and the cutover recipe: `operator-master/docs/k3s-services.md`. Skill: `operator-master/.claude/skills/deploy-git-event-hub/SKILL.md`.

Do not run `kubectl apply` on a live object that Argo CD owns, and do not `kubectl edit`: self-heal reverts it. Do not print a secret.

## Flow

1. A push to `master` starts CI (`.github/workflows/ci.yml`). A deploy starts only after that CI run finishes with success. A failed CI run does not deploy. A pull request does not deploy.
2. GitHub then starts `.github/workflows/deploy.yml` from the default branch. The jobs check out the commit that CI tested (`head_sha`). They accept that commit only when it is a push to `master` in this repository. The workflow checks `deploy/k8s/config/config.yaml` again, then builds.
3. Set a branch protection rule on `master` that requires the CI workflow. That rule is a GitHub setting. A person creates it. This repository does not set it. The rule must let `github-actions[bot]` push the tag commit to `master` (step 5).
4. The build job builds `apps/server/Dockerfile` for `linux/amd64` and pushes `ghcr.io/kevinle128/git-event-hub:<short-sha>`. It also builds `deploy/hook-sync/Dockerfile` (the script image of the CronJob `gitlab-hook-sync`) with the same tag. The tag is the first 7 characters of the commit. The workflow does not push `latest`.
5. The deploy job checks out the tip of `master`, sets `newTag` in `deploy/k8s/kustomization.yaml` and pushes the commit `chore(deploy): set image tag to <sha> [skip ci]`. The `[skip ci]` marker stops another run.
6. Argo CD polls about every 3 minutes, applies the change and rolls the pod (`Recreate`). The migrations run at start.
7. Run the workflow by hand (`workflow_dispatch`) for a commit that CI already passed, or for a rollback: `gh workflow run deploy.yml --repo kevinle128/git-event-hub -f ref=<sha>`. A manual run checks the config first and does not wait for a new CI run.

To ask Argo CD for a sync at once, see `docs/k3s-services.md` in operator-master.

## Secret

The Secret `git-event-hub-env` in the namespace `git-event-hub` is created by hand from the OMB Vault. The key names are in `deploy/k8s/README.md`. The workflow never writes it. The two `OMB_*_EVENT_SECRET` values must equal the OMB Vault secrets of the connectors (`GITHUB_EVENT_HUB_SECRET` and `GITLAB_EVENT_HUB_SECRET` by default).

## Config change

Edit `deploy/k8s/config/config.yaml` (subscribers, sinks, `repos` globs) and merge to `master`. Argo CD updates the ConfigMap, the kubelet updates the mounted file, and the hub reloads it within seconds. No restart is needed, except for `server`, `database` and `log`, and for a changed environment variable.

`*` in a `repos` glob does not match `/`. A GitLab project in a subgroup needs a longer glob.

## Funnel and webhook URLs

Funnel on the VTC dev server uses port 8443. It removes the path prefix, then forwards the request. The hub has the prefix `/git-event-hub`. Do not use the prefix `/hooks`: after Funnel removes `/hooks`, the hub would see `/github` instead of `/hooks/github`.

| Item | Value |
|---|---|
| Funnel public URL | `https://vtc.taildae6a9.ts.net:8443/git-event-hub` |
| Forward to | `http://100.88.18.71:8099` (the `hostPort` of the hub pod on the tailnet address of the node) |
| GitHub App webhook URL | `https://vtc.taildae6a9.ts.net:8443/git-event-hub/hooks/github` |
| GitLab webhook URL | `https://vtc.taildae6a9.ts.net:8443/git-event-hub/hooks/gitlab` |
| In cluster | `http://hub.git-event-hub.svc.cluster.local:8080` |

`hostPort` does not answer on `127.0.0.1`, so Funnel must point at the tailnet address. Use `tailscale funnel --bg --https=8443 --set-path=/git-event-hub <target>`, never `tailscale serve` on that port.

Funnel also exposes `/healthz`, `/metrics` and `/api/*` through the same public prefix. `HUB_API_TOKEN` and `HUB_ADMIN_TOKEN` must be long random values. The read endpoints refuse every request when `HUB_API_TOKEN` is empty, and the subscription API answers 503 when `HUB_ADMIN_TOKEN` is empty. A weak value is public. In-cluster callers use the Service, not Funnel.

The hub sends events to OpenMausBot at `https://minis-mac-mini.taildae6a9.ts.net:8451/events/github-event` and `.../events/gitlab-event`. The pod must be able to open those URLs on the tailnet. If it cannot, set `hostNetwork: true` and `dnsPolicy: ClusterFirstWithHostNet` on the hub pod (as GoClaw does) and test again.

## Subscription API

Systems such as Plane subscribe through `PUT /api/subscriptions/{consumer}` with the admin token (`HUB_ADMIN_TOKEN`, key `HUB_ADMIN_TOKEN` in the Secret). Add the key to the Secret `git-event-hub-env` from the OMB Vault before the deploy that ships the API. Without it the API answers 503 and the rest of the hub works. The admin token is a separate value from `HUB_API_TOKEN`. The README section "Consumer subscriptions" describes the endpoints. The deploy adds the table `consumer_subscriptions` (migration `000003`); take a backup first, as in "Postgres backup".

## Connect GitLab group `vtc/nt`

The hub accepts GitLab projects `vtc/nt/**` (`sources[gitlab].repos` in `deploy/k8s/config/config.yaml`; a merge to `master` reloads it). Then send the group events to the hub:

1. Do not use a group webhook. GitLab `git.oceanlabs.dev` has no Premium license. It accepts a group webhook and its test button returns `201`, but it never sends real events (verified on 2026-12-15: group hook 369 got only the test delivery, no event for a real merge request, so it was removed).
2. Project hooks: `scripts/gitlab-project-hooks.py` creates or updates one project hook for each project of the group, subgroups included. Push events are off, because the hub drops them. It reads the GitLab token and the secret from environment variables (`GITLAB_ADMIN_TOKEN` and `GITLAB_WEBHOOK_TOKEN` by default) and never prints them. Run it through `omb secrets run`. A dry run is the default and writes nothing:

   ```sh
   omb secrets run -- python3 scripts/gitlab-project-hooks.py \
     --gitlab-url <GitLab base URL> --group vtc/nt \
     --hook-url https://vtc.taildae6a9.ts.net:8443/git-event-hub/hooks/gitlab
   ```

   Read the plan, then add `--apply`. A second run changes nothing. A CronJob runs it again every 2 hours (see "Automatic re-run" below), so a new repository gets its hook without a person. The hooks send merge request, pipeline and note events to `https://vtc.taildae6a9.ts.net:8443/git-event-hub/hooks/gitlab` with the secret token `GITLAB_WEBHOOK_TOKEN` (the same value in the OMB Vault and in the Secret `git-event-hub-env`). Applied on 2026-12-15 to the 8 projects of `vtc/nt`. GitLab does not return the secret of a hook, so use `--rotate-secret` to write a new secret on existing hooks.
3. Check: a real merge request event shows in the hook's recent events (Settings → Webhooks → Edit) with `202`, and the hub log has a `webhook accepted` line with `"source":"gitlab"`. A test button result alone does not prove delivery. A request to the hook URL with a wrong token gets `401`, and with the right token it passes the check (a body that is not a GitLab payload gets `400`).

### Automatic re-run

The CronJob `gitlab-hook-sync` (`deploy/k8s/hook-sync.yaml`) runs the script with `--apply` at minute 0 of every second hour (Asia/Ho_Chi_Minh). It creates a missing hook, puts back a hook that someone changed, and changes nothing when all hooks match. It never passes `--rotate-secret`. It reads `GITLAB_ADMIN_TOKEN` and `GITLAB_WEBHOOK_TOKEN` from the Secret `git-event-hub-env`.

- Before the first run, add the key `GITLAB_ADMIN_TOKEN` to the Secret `git-event-hub-env` from the OMB Vault (the same way as the other keys; see "Secret"). Without it the Job fails with `CreateContainerConfigError`.
- The image is `ghcr.io/kevinle128/git-event-hub-hook-sync:<short-sha>`. The deploy workflow builds it from `deploy/hook-sync/Dockerfile` together with the hub image and gives it the same tag. The script has one copy, in `scripts/`. Argo CD cannot read a file outside `deploy/k8s` into a ConfigMap, so the image carries the script. The GHCR package must be public, like the hub package.
- Run it now: `kubectl -n git-event-hub create job --from=cronjob/gitlab-hook-sync gitlab-hook-sync-manual`. Read the result with `kubectl -n git-event-hub logs job/gitlab-hook-sync-manual`; the last line is `<n> change(s) of <m> project(s) (applied)`. Delete the manual Job afterwards. It is not owned by Argo CD, and a Job removes itself after 7 days.
- A failed run (GitLab error, token rejected, network error) exits non-zero, so `kubectl -n git-event-hub get jobs` shows it as failed. The last 3 failed Jobs stay.

### Custom issue tracker

`PUT /groups/343/integrations/custom-issue-tracker` sets the tracker with project URL `https://vtc.taildae6a9.ts.net:8131/game-mobile-studio/`, issues URL `.../browse/NT-:id/` and the project URL as new issue URL. The group had an active Jira integration that every project inherited, and GitLab rendered `NT-42` through Jira (`oceanlabs-team.atlassian.net`). On 2026-12-15 the owner turned Jira off for `vtc/nt`: `DELETE /groups/343/integrations/jira` and `DELETE /projects/<id>/integrations/jira` for each of the 8 projects (the group change did not reach the project copies). GitLab replaces `:id` with the number only, so the URL keeps the `NT-` prefix. A markdown render of `NT-42` in a project now links to `https://vtc.taildae6a9.ts.net:8131/game-mobile-studio/browse/NT-42/`. A new project of the group inherits the group settings, so check that its Jira stays off.

Test the script: `python3 -m unittest scripts/test_gitlab_project_hooks.py`.

Rollback: delete the hooks in GitLab (the script has no delete), and remove the `repos` entry from the config.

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
- Run `scripts/gitlab-project-hooks.py --apply` for the GitLab group and store the token in the OMB Vault.
- Create the Secret `git-event-hub-env` from the Vault values.
- Apply the Argo CD Application (cutover step 6).
- Create or repoint the Funnel route.
- Confirm the subscriber list and the `repos` globs in `deploy/k8s/config/config.yaml`.
- On GitHub, require the CI workflow in the branch protection rule for `master` and let `github-actions[bot]` push the tag commit.
- Make the GHCR package public, or add an image pull Secret.
