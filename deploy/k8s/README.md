# git-event-hub on K3s (`common-dev`)

Kustomize base for the namespace `git-event-hub`. Argo CD deploys it from `master`, path `deploy/k8s`.
The cluster, Argo CD and the cutover recipe are described in the operator repo `docs/k3s-services.md`.
The operator runbook of this repository is `docs/deploy.md`.

| Workload | Port | Service | Volume (`local-path`, RWO) |
|---|---|---|---|
| `hub` (Deployment, 1 replica, `Recreate`) | 8080 in the pod; host port 8099 on the tailnet address `100.88.18.71` | `hub:8080`, in cluster `http://hub.git-event-hub.svc.cluster.local:8080` | none |
| `postgres` (StatefulSet, `postgres:16-alpine`) | 5432 | `postgres:5432` | `data-postgres-0` 5 Gi at `/var/lib/postgresql/data` (`PGDATA` is the subdirectory `pgdata`) |
| `postgres-backup` (CronJob, 03:00 Asia/Ho_Chi_Minh) | none | none | `hub-backups` 2 Gi, the newest 7 dumps stay |
| `gitlab-hook-sync` (CronJob, every 2 hours, Asia/Ho_Chi_Minh) | none | none | none |

Files:

- `kustomization.yaml`: resources, the ConfigMap generator and the image tag. CI rewrites `newTag` after each build.
- `config/config.yaml`: the production hub config. The ConfigMap `git-event-hub-config` is generated from it with
  `disableNameSuffixHash: true`, and the Deployment mounts it as a directory (no `subPath`). The kubelet updates the mounted
  file in place, and the hub reloads it within 2 s, so a config change in Git does not restart the pod.
- `check.sh`: renders the manifests and asserts the invariants above. CI runs it.
- `argocd-application.yaml`: applied by hand once, at the end of the cutover.

## Secret

The Secret `git-event-hub-env` is created by hand from the OMB Vault. Git holds no value. These are the key names:

| Key | Used by |
|---|---|
| `DATABASE_URL` | hub (`postgres://postgres:<password>@postgres:5432/git-event-hub?sslmode=disable`) |
| `POSTGRES_PASSWORD` | postgres, backup |
| `GITHUB_WEBHOOK_SECRET` | hub |
| `GITLAB_WEBHOOK_TOKEN` | hub, gitlab-hook-sync |
| `GITLAB_ADMIN_TOKEN` | gitlab-hook-sync (GitLab API token that lists the projects of `vtc/nt` and writes their hooks) |
| `HUB_API_TOKEN` | hub (bearer of `GET /api/events`, `GET /api/deliveries` and `/metrics`) |
| `HUB_ADMIN_TOKEN` | hub (bearer of the subscription API `/api/subscriptions/*` and `/api/admin/check`; while it is empty the API answers 503) |
| `OMB_GITHUB_EVENT_SECRET` | hub (HMAC for the OMB connector `github-event`) |
| `OMB_GITLAB_EVENT_SECRET` | hub (HMAC for the OMB connector `gitlab-event`) |

`DATABASE_URL` must use the same password as `POSTGRES_PASSWORD`. Create the Secret from files in a temp directory of
mode 700 (each file of mode 600), as described in `docs/k3s-services.md` ("Secrets"), then delete the directory.
Never use `kubectl apply` with a manifest that holds a value, and never print a value.

## Image

The hub image is `ghcr.io/kevinle128/git-event-hub:<short-sha>`. The CronJob `gitlab-hook-sync` uses `ghcr.io/kevinle128/git-event-hub-hook-sync:<short-sha>` (`deploy/hook-sync/Dockerfile`, Python and `scripts/gitlab-project-hooks.py`), built with the same tag. The node pulls both without a credential, so each GHCR package
must be public (a package made from a public repository is public by default; check it).

## Public webhooks

Tailscale Funnel `:8443/git-event-hub` forwards to `http://100.88.18.71:8099`. `hostPort` does not answer on
`127.0.0.1`, so the target is the tailnet address. The public URLs do not change:
`https://vtc.taildae6a9.ts.net:8443/git-event-hub/hooks/github` and `.../hooks/gitlab`. Change a path on port 8443 with
`tailscale funnel --bg --https=8443 --set-path=/git-event-hub <target>`, never with `tailscale serve` (it switches Funnel
off for the whole port).

## Rollback

Revert the `newTag` commit on `master`; Argo CD rolls back. A rollback to an older image does not undo a migration.
