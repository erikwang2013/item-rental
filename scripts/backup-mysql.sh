#!/usr/bin/env bash
# MySQL 逻辑备份（单库全量）：mysqldump --single-transaction + gzip，按天保留。
# 用法:
#   MYSQL_ROOT_PASSWORD='...' bash scripts/backup-mysql.sh
# 可选 env:
#   MYSQL_CONTAINER  容器名(默认 rental-mysql-prod);设为 none 时用本机 mysqldump
#   MYSQL_DATABASE   库名(默认 rental)
#   MYSQL_USER       用户(默认 root)
#   BACKUP_DIR       输出目录(默认 ./backups)
#   KEEP_DAYS        保留天数(默认 7)
# 建议 cron 每日执行并把 BACKUP_DIR 放到异地/对象存储。
set -euo pipefail

DB="${MYSQL_DATABASE:-rental}"
OUT_DIR="${BACKUP_DIR:-./backups}"
KEEP_DAYS="${KEEP_DAYS:-7}"
USER="${MYSQL_USER:-root}"
CONTAINER="${MYSQL_CONTAINER:-rental-mysql-prod}"
: "${MYSQL_ROOT_PASSWORD:?MYSQL_ROOT_PASSWORD must be set}"

mkdir -p "$OUT_DIR"
FILE="$OUT_DIR/${DB}-$(date +%Y%m%d-%H%M%S).sql.gz"
trap 'rm -f "$FILE"' ERR

if [ "$CONTAINER" = "none" ]; then
  MYSQL_PWD="$MYSQL_ROOT_PASSWORD" mysqldump -u"$USER" \
    --single-transaction --routines --triggers "$DB" | gzip > "$FILE"
else
  docker exec -e MYSQL_PWD="$MYSQL_ROOT_PASSWORD" "$CONTAINER" \
    mysqldump -u"$USER" --single-transaction --routines --triggers "$DB" | gzip > "$FILE"
fi
gzip -t "$FILE"
trap - ERR

find "$OUT_DIR" -type f -name "${DB}-*.sql.gz" -mtime +"$KEEP_DAYS" -delete
echo "backup ok: $FILE"
