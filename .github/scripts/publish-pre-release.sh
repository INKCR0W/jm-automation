#!/usr/bin/env bash
set -euo pipefail

# 仓库只保留这一个预发布，release 按 tag_name 全等筛选后用 id 操作，tag 只改 refs/tags/pre-release
# 同时只能有一个实例运行，由 workflow 的并发组保证
# 仓库不能开启 immutable releases，否则旧版删除后这个 tag 名再也不能用来发布
readonly tag="pre-release"

repo="repos/$GITHUB_REPOSITORY"
repo_url="$GITHUB_SERVER_URL/$GITHUB_REPOSITORY"

archives=(
  dist/jm-automation-linux-amd64.tar.gz
  dist/jm-automation-linux-arm64.tar.gz
  dist/jm-automation-windows-amd64.zip
  dist/jm-automation-darwin-amd64.tar.gz
  dist/jm-automation-darwin-arm64.tar.gz
)

stage="preparing the release"
release_id=""
# 脚本退出时如何处理自己建的草稿：discard 删除，keep 保留，留空表示没有草稿或已经发布
draft_action=""

finish() {
  local status=$?
  trap - EXIT
  if [[ $status -ne 0 ]]; then
    echo "::error::Pre-release failed while $stage."
  fi
  case "$draft_action" in
    discard)
      if ! gh api --method DELETE "$repo/releases/$release_id" --silent; then
        echo "::error::Could not delete draft release $release_id. The next run that publishes will delete it."
        status=1
      fi
      ;;
    keep)
      echo "::error::Release $release_id has all verified files but was not confirmed as published. Check the error above first. If main is still at $GITHUB_SHA, re-run this job. Otherwise the run for the latest main commit publishes a new one; re-run that one if it failed."
      ;;
  esac
  exit "$status"
}
trap finish EXIT

require_current_main() {
  local current_sha
  stage="checking the current main commit"
  current_sha=$(gh api "$repo/git/ref/heads/main" | jq -er '.object.sha | strings | select(test("^([0-9a-f]{40}|[0-9a-f]{64})$"))')
  if [[ "$current_sha" != "$GITHUB_SHA" ]]; then
    echo "Skipping pre-release for $GITHUB_SHA because main is now $current_sha."
    exit 0
  fi
}

# gh 遇到错误时只给一句概括，具体原因在响应体里，失败时把它也打到日志
request() {
  local body
  if body=$(gh api "$@"); then
    echo "$body"
  else
    echo "$body" >&2
    return 1
  fi
}

# 不符时输出期望值与实际值的差异
verify_release() {
  local expected_draft=$1 expected actual
  expected=$(jq -nS \
    --arg tag "$tag" --arg sha "$GITHUB_SHA" --arg url "$repo_url/releases/download/$tag" \
    --argjson draft "$expected_draft" --argjson manifest "$manifest" '{
      tag_name: $tag, draft: $draft, prerelease: true,
      target_commitish: (if $draft then $sha else null end),
      assets: [$manifest[] | . + {state: "uploaded", url: (if $draft then null else $url + "/" + .name end)}]
    }')
  actual=$(gh api "$repo/releases/$release_id" | jq -S --argjson draft "$expected_draft" '{
      tag_name, draft, prerelease,
      target_commitish: (if $draft then .target_commitish else null end),
      assets: [.assets[] | {name, size, digest, state, url: (if $draft then null else .browser_download_url end)}] | sort_by(.name)
    }')
  diff -u --label expected --label actual <(echo "$expected") <(echo "$actual") >&2
}

read_tag_sha() {
  gh api "$repo/git/matching-refs/tags/$tag" |
    jq -r --arg ref "refs/tags/$tag" '.[] | select(.ref == $ref) | .object.sha'
}

delete_published() {
  local error
  request --method DELETE "$repo/releases/$1" >/dev/null && return
  # 请求报错时删除也可能已经生效，404 才说明旧版没了，查不到结果时保留草稿并停下
  if error=$(gh api "$repo/releases/$1" --silent 2>&1); then
    draft_action=discard
    return 1
  fi
  echo "$error" >&2
  [[ "$error" == *"HTTP 404"* ]]
}

publish_draft() {
  local delay_seconds
  for delay_seconds in 2 5 0; do
    # 不带 tag_name 时 GitHub 偶尔会发布成 untagged-<hash>，重跑也不会清理它
    request --method PATCH "$repo/releases/$release_id" \
      -f tag_name="$tag" -F draft=false -f make_latest=false >/dev/null && return
    # 请求报错时发布也可能已经生效
    [[ $(gh api "$repo/releases/$release_id" --jq .draft) == false ]] && return
    sleep "$delay_seconds"
  done
  return 1
}

changelog=$(git log -10 --pretty=format:'- %s (%h)' --no-merges)
notes=$(cat <<EOF
## 开发版本

此版本由 main 自动构建，建议生产环境使用[稳定版本]($repo_url/releases/latest)。

- 版本号：\`$VERSION\`
- Commit：[\`$GITHUB_SHA\`]($repo_url/commit/$GITHUB_SHA)

### 最近更新

$changelog

### 使用方法

下载并解压对应平台的文件，然后参考[项目说明]($repo_url/blob/main/README.md)配置和使用。macOS 二进制需要 macOS 13 或以上版本。
EOF
)

manifest=$(
  set -e
  for archive in "${archives[@]}"; do
    if [[ ! -s "$archive" ]]; then
      echo "::error::Missing or empty release archive: $archive" >&2
      exit 1
    fi
    hash=$(sha256sum "$archive")
    size=$(stat -c %s "$archive")
    printf '%s\t%s\tsha256:%s\n' "${archive##*/}" "$size" "${hash%% *}"
  done | jq -Rn '[inputs | split("\t") | {name: .[0], size: (.[1] | tonumber), digest: .[2]}] | sort_by(.name)'
)

require_current_main

stage="creating the draft release"
created=$(request --method POST "$repo/releases" \
  -f tag_name="$tag" -f target_commitish="$GITHUB_SHA" -f name="Pre-release $VERSION" -f body="$notes" \
  -F draft=true -F prerelease=true)
release_id=$(jq -er '.id | numbers' <<<"$created")
draft_action=discard
upload_url=$(jq -er '.upload_url | strings | sub("\\{.*"; "")' <<<"$created")

for archive in "${archives[@]}"; do
  stage="uploading ${archive##*/}"
  request --method POST "$upload_url?name=${archive##*/}" \
    -H "Content-Type: application/octet-stream" --input "$archive" >/dev/null
done

stage="verifying the draft release"
verify_release true

stage="listing existing pre-releases"
others=$(gh api --paginate "$repo/releases?per_page=100" | jq -c --arg tag "$tag" --argjson id "$release_id" \
  '.[] | select(.tag_name == $tag and .id != $id) | {id, draft}')
published_ids=$(jq 'select(.draft == false) | .id' <<<"$others")
leftover_draft_ids=$(jq 'select(.draft == true) | .id' <<<"$others")

require_current_main

# 旧版还在时先移动 tag，权限或规则不允许时不会影响旧版，也能缩短删除后的空窗
stage="moving the $tag tag"
tag_sha=$(read_tag_sha)
if [[ -n "$tag_sha" && "$tag_sha" != "$GITHUB_SHA" ]]; then
  request --method PATCH "$repo/git/refs/tags/$tag" -f sha="$GITHUB_SHA" -F force=true >/dev/null
fi

stage="deleting the old pre-release"
draft_action=keep
for id in $published_ids; do
  delete_published "$id"
done

stage="publishing the new pre-release"
publish_draft
draft_action=""

stage="verifying the published pre-release"
verify_release false
tag_sha=$(read_tag_sha)
if [[ "$tag_sha" != "$GITHUB_SHA" ]]; then
  echo "Tag $tag points to ${tag_sha:-nothing}, expected $GITHUB_SHA." >&2
  exit 1
fi

stage="deleting leftover drafts"
for id in $leftover_draft_ids; do
  request --method DELETE "$repo/releases/$id" >/dev/null
done

echo "Published $VERSION: $repo_url/releases/tag/$tag"
