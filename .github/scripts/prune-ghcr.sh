#!/usr/bin/env bash
set -euo pipefail

package="${PACKAGE:?PACKAGE is required}"
owner="${OWNER:?OWNER is required}"
keep="${KEEP:-20}"
days="${DAYS:-90}"
dry_run="${DRY_RUN:-true}"
if [[ "$dry_run" != "false" ]]; then
  dry_run=true
fi

owner_type=$(gh api "users/${owner}" --jq .type)
if [[ "$owner_type" == "Organization" ]]; then
  base="orgs/${owner}"
else
  base="users/${owner}"
fi

versions=$(gh api --paginate "${base}/packages/container/${package}/versions?per_page=100" --jq '.[]' | jq -s '.')

doomed=$(jq -r --argjson days "$days" --argjson keep "$keep" '
  [ .[]
    | select((.metadata.container.tags | length) > 0)
    | select(all(.metadata.container.tags[]; test("^[0-9a-f]{40}$"))) ]
  | sort_by(.created_at) | reverse
  | .[$keep:]
  | map(select((.created_at | fromdateiso8601) < (now - $days * 86400)))
  | .[] | "\(.id) \(.created_at) \(.metadata.container.tags | join(","))"
' <<<"$versions")

failed=0
doomed_ids=""
if [[ -z "$doomed" ]]; then
  echo "nothing to delete"
else
  while read -r id created tags; do
    if [[ "$dry_run" == "true" ]]; then
      echo "would delete version ${id} (${tags}, created ${created})"
      doomed_ids="${doomed_ids} ${id}"
    else
      echo "deleting version ${id} (${tags}, created ${created})"
      if gh api -X DELETE "${base}/packages/container/${package}/versions/${id}"; then
        doomed_ids="${doomed_ids} ${id}"
      else
        echo "failed to delete version ${id}" >&2
        failed=1
      fi
    fi
  done <<<"$doomed"
fi

if [[ "$failed" -ne 0 ]]; then
  echo "skipping orphan deletion: a version delete failed" >&2
  exit 1
fi

registry="https://ghcr.io"
repo="${owner}/${package}"
accept="application/vnd.oci.image.index.v1+json,application/vnd.oci.image.manifest.v1+json,application/vnd.docker.distribution.manifest.list.v2+json,application/vnd.docker.distribution.manifest.v2+json"

registry_token="${GH_TOKEN:-${GITHUB_TOKEN:-}}"
curl_auth=()
if [[ -n "$registry_token" ]]; then
  curl_auth=(-u "token:${registry_token}")
fi

if ! token=$(curl -fsS "${curl_auth[@]+"${curl_auth[@]}"}" "${registry}/token?service=ghcr.io&scope=repository:${repo}:pull" | jq -er .token); then
  echo "skipping orphan deletion: could not get a registry token" >&2
  exit 1
fi

registry_get() {
  local url=$1 out status
  out=$(mktemp)
  if ! status=$(curl -sS -o "$out" -w '%{http_code}' -H "Authorization: Bearer ${token}" -H "Accept: ${accept}" "$url"); then
    rm -f "$out"
    return 1
  fi
  if [[ "$status" == "200" ]]; then
    cat "$out"
    rm -f "$out"
    return 0
  fi
  rm -f "$out"
  if [[ "$status" == "404" && "$url" == */referrers/* ]]; then
    echo '{"manifests":[]}'
    return 0
  fi
  echo "registry returned ${status} for ${url}" >&2
  return 1
}

work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
referenced_file="${work}/referenced"
visited_file="${work}/visited"
printf '%s\n' "$doomed_ids" | tr ' ' '\n' | sed '/^$/d' >"${work}/gone"
: >"$referenced_file"
: >"$visited_file"
max_depth=5

collect() {
  local digest=$1 depth=$2 manifest children subject referrers
  grep -qxF "$digest" "$visited_file" && return 0
  if [[ "$depth" -gt "$max_depth" ]]; then
    echo "index nesting deeper than ${max_depth} at ${digest}" >&2
    return 1
  fi
  echo "$digest" >>"$visited_file"
  echo "$digest" >>"$referenced_file"
  manifest=$(registry_get "${registry}/v2/${repo}/manifests/${digest}") || return 1
  children=$(jq -r '.manifests[]?.digest' <<<"$manifest") || return 1
  referrers=$(registry_get "${registry}/v2/${repo}/referrers/${digest}") || return 1
  jq -r '.manifests[]?.digest' <<<"$referrers" >>"$referenced_file" || return 1
  for subject in $children; do
    collect "$subject" $((depth + 1)) || return 1
  done
}

surviving=$(jq -r --rawfile gone "${work}/gone" '
  ($gone | split("\n") | map(select(length > 0) | tonumber)) as $gone
  | .[]
  | select((.metadata.container.tags | length) > 0)
  | select(.id as $id | $gone | index($id) | not)
  | .name
' <<<"$versions")

while read -r digest; do
  [[ -n "$digest" ]] || continue
  if ! collect "$digest" 0; then
    echo "skipping orphan deletion: a manifest fetch failed" >&2
    exit 1
  fi
done <<<"$surviving"

candidates=$(jq -r --argjson days "$days" --rawfile referenced "$referenced_file" '
  ($referenced | split("\n") | map(select(length > 0))) as $keepers
  | .[]
  | select((.metadata.container.tags | length) == 0)
  | select((.created_at | fromdateiso8601) < (now - $days * 86400))
  | select(.name as $n | $keepers | index($n) | not)
  | "\(.id) \(.name) \(.created_at)"
' <<<"$versions")

orphans=""
while read -r id name created; do
  [[ -n "$id" ]] || continue
  if ! manifest=$(registry_get "${registry}/v2/${repo}/manifests/${name}"); then
    echo "skipping orphan deletion: could not read ${name}" >&2
    exit 1
  fi
  if jq -e '(.mediaType // "" | test("index|manifest\\.list")) or has("manifests")' <<<"$manifest" >/dev/null; then
    echo "keeping untagged index ${name} (version ${id})"
    continue
  fi
  orphans="${orphans}${id} ${name} ${created}"$'\n'
done <<<"$candidates"

if [[ -z "$orphans" ]]; then
  echo "no orphaned manifests to delete"
  exit 0
fi

while read -r id name created; do
  [[ -n "$id" ]] || continue
  if [[ "$dry_run" == "true" ]]; then
    echo "would delete orphan version ${id} (${name}, created ${created})"
  else
    echo "deleting orphan version ${id} (${name}, created ${created})"
    if ! gh api -X DELETE "${base}/packages/container/${package}/versions/${id}"; then
      echo "failed to delete orphan version ${id}" >&2
      failed=1
    fi
  fi
done <<<"$orphans"

exit "$failed"
