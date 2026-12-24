# PFAEngine backup sidecar (DR wave 3) — docs/DR.md.
#
# postgres:16-alpine ships pg_dump/pg_restore/psql (16 matches the compose
# postgis/postgis:16 data tier). bash is required by the scripts; curl is
# used for the optional storage-svc (OpenDAL) upload; python3+psycopg2 keep
# the COPY-mode fallback available in-image (used only if pg_dump is ever
# absent — pg_dump -Fc is the production path).
FROM postgres:16-alpine

RUN apk add --no-cache bash curl python3 py3-psycopg2

COPY scripts/backup.sh /usr/local/bin/backup.sh
COPY scripts/restore-verify.sh /usr/local/bin/restore-verify.sh
RUN chmod +x /usr/local/bin/backup.sh /usr/local/bin/restore-verify.sh

# BACKUP_CRON: standard 5-field cron expression, default 02:17 UTC daily
# (off-the-hour to avoid the top-of-hour thundering herd). Override per env.
ENV BACKUP_DIR=/backups \
    RETENTION_DAYS=14 \
    BACKUP_CRON="17 2 * * *"

# Durable local copy; the optional storage-svc upload (STORAGE_SVC_URL +
# STORAGE_SVC_TOKEN) is the off-box copy. Restore drills mount this volume
# read-only and run restore-verify.sh by hand (see docs/DR.md).
VOLUME ["/backups"]

# cron runs with a bare environment, so capture the container env at start
# into /etc/backup.env and source it in the job. Logs go to the container
# stdout (docker logs / kubectl logs).
# In Kubernetes do NOT run this image's crond: use the native CronJob
# (deploy/k8s/backup-cronjob.yaml) which runs backup.sh directly.
CMD ["sh", "-c", "\
printenv | grep -E '^(DATABASE_URL|BACKUP_DIR|RETENTION_DAYS|BACKUP_MODE|STORAGE_SVC_URL|STORAGE_SVC_TOKEN)=' > /etc/backup.env && \
printf '%s %s\n' \"$BACKUP_CRON\" '. /etc/backup.env; /usr/local/bin/backup.sh >>/proc/1/fd/1 2>&1' | crontab - && \
exec crond -f"]
