latest=$(find /backups -maxdepth 1 -name 'doorstep-*.dump' | sort | tail -n 1)
if [ -z "$latest" ]; then
  echo "restore: no doorstep-*.dump in /backups" >&2
  exit 1
fi
echo "restore: $latest, last backup success $(cat /backups/last-success 2>/dev/null || echo unknown)"
pg_restore --exit-on-error --single-transaction --no-owner --no-acl \
  --username "$POSTGRES_USER" --dbname "$POSTGRES_DB" "$latest"
echo "restore: done"
