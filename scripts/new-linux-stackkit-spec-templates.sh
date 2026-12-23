#!/usr/bin/env bash
# Generates the three platform-independent StackKits spec templates on Linux
# from the pinned StackKits release. Shared by Delivery Windows client and the
# hosted installed-client smoke so both package identical templates.
set -euo pipefail
umask 077
work_root="$(mktemp -d /tmp/homelab-spec-templates.XXXXXXXX)"
trap 'rm -rf -- "$work_root"' EXIT
release_dir="$work_root/release"
# Private Delivery and the public self-host export read the same release lock.
# shellcheck source=scripts/stackkits-release-env.sh
. ./scripts/stackkits-release-env.sh
load_stackkits_release scripts/os-compat/depot-matrix.json
echo "pinned StackKits release: ${STACKKIT_RELEASE_TAG}"
url="https://github.com/${STACKKIT_RELEASE_REPO}/releases/download/${STACKKIT_RELEASE_TAG}/${STACKKIT_RELEASE_ARCHIVE}"
curl --fail --silent --show-error --location "$url" --output "$work_root/release.tar.gz"
echo "${STACKKIT_RELEASE_ARCHIVE_SHA256}  $work_root/release.tar.gz" | sha256sum -c -
mkdir -p "$release_dir"
tar --extract --gzip --file "$work_root/release.tar.gz" --directory "$release_dir"
test -x "$release_dir/stackkit"
identity="$("$release_dir/stackkit" --no-log version)"
grep -Fqx "stackkit version ${STACKKIT_RELEASE_TAG#v}" <<< "$identity"
grep -Fqx "  Git commit: $STACKKIT_RELEASE_PUBLIC_COMMIT" <<< "$identity"
for kit in basement-kit cloud-kit modern-homelab; do
  api_version="$(jq -er '.apiVersion' "docs/examples/seeds/$kit/stack-spec.yaml")"
  if [[ "$api_version" != stackkit/v2alpha2 ]]; then
    echo "Unsupported recorded StackKits template API for $kit: $api_version" >&2
    exit 1
  fi
  authoring_args=(--api-version "$api_version" --catalog-defaults)
  # init refuses a reserved --domain as the identity origin and remote access
  # is the default for every kit (D-2026-12-16-06). Basement opts into its
  # offline lab.home template through --local-only. Cloud and Modern
  # require a domain and get the kombify-owned placeholder the projection never
  # lets a deployment inherit.
  # STACKKIT_NETWORK_ENV=home: a template is not a host install, so Basement's
  # placement admission must not depend on this runner's public address.
  case "$kit" in
    basement-kit) authoring_args+=(--local-only) ;;
    *) authoring_args+=(--address-zone custom-domain --domain template.smoke.stackkit.cc) ;;
  esac
  template_dir="$work_root/tpl/$kit"
  custody_dir="$work_root/custody/$kit"
  mkdir -p "$template_dir" "$custody_dir"
  ( cd "$template_dir" && STACKKIT_NETWORK_ENV=home STACKKIT_CUSTODY_DIR="$custody_dir" "$release_dir/stackkit" --no-log init "$kit" \
      --non-interactive \
      --name homelab-spec-template \
      --owner-source=local \
      --owner-email owner@smoke.stackkit.cc \
      --owner-username owner \
      "${authoring_args[@]}" )
  spec="$template_dir/stack-spec.yaml"
  test -s "$spec"
  jq -e --arg kit "$kit" --arg api "$api_version" \
    '.apiVersion == $api and .kind == "StackSpec" and .kit.slug == $kit' \
    "$spec" >/dev/null
  STACKKIT_CUSTODY_DIR="$custody_dir" "$release_dir/stackkit" --no-log --chdir "$template_dir" --spec stack-spec.yaml validate
  mkdir -p "$work_root/out/$kit"
  cp "$spec" "$work_root/out/$kit/stack-spec.yaml"
  printf '%s %s\n' "$kit" "$(sha256sum "$spec" | cut -d' ' -f1)" >> "$work_root/digests"
  echo "spec template: $kit"
done

# The controller may receive templates from a separate Linux job. Bind their
# bytes to the release before the artifact crosses that boundary.
jq -Rn --arg tag "$STACKKIT_RELEASE_TAG" --arg archive "$STACKKIT_RELEASE_ARCHIVE_SHA256" \
  --arg index "$STACKKIT_RELEASE_INDEX_SHA256" \
  '{release:$tag, archiveSha256:$archive, indexSha256:$index, templates:([inputs | split(" ") | {key:.[0], value:.[1]}] | from_entries)}' \
  < "$work_root/digests" > "$work_root/out/stackkits-template-receipt.json"
mkdir -p dist/spec-templates
cp -R "$work_root/out/." dist/spec-templates/
