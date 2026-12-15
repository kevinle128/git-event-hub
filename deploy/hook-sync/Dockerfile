# Runs scripts/gitlab-project-hooks.py from the CronJob in deploy/k8s/hook-sync.yaml.
# Build from the repository root: docker build -f deploy/hook-sync/Dockerfile .
# The script uses only the standard library, so the image needs no pip install.
# The hub image stays free of Python, and the script has one copy in Git: Argo CD cannot
# read it from outside deploy/k8s into a ConfigMap, so the image carries it.
FROM python:3.13-alpine3.22

RUN adduser -D -H -u 10001 hooksync

COPY scripts/gitlab-project-hooks.py /app/gitlab-project-hooks.py

# A read-only root filesystem cannot take .pyc files.
ENV PYTHONDONTWRITEBYTECODE=1 PYTHONUNBUFFERED=1
USER 10001
ENTRYPOINT ["python3", "/app/gitlab-project-hooks.py"]
