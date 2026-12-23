#!/bin/sh
# Sourced by the image build, Guard and the Linux template generator.
# Pass the matrix path or "-" for the exact source revision on stdin.
load_stackkits_release() {
    stackkit_fields=$(jq -ser '
        def exact($pattern): type == "string" and test("\\A" + $pattern + "\\z");
        if length != 1 or .[0].schemaVersion != "homelab.stackkits-linux-matrix/v1"
        then error("expected one StackKits release matrix") else .[0].stackkits end
        | if (.release | exact("v(0|[1-9][0-9]*)(\\.(0|[1-9][0-9]*)){2}"))
          and .repository == "kombifyio/StackKits"
          and .kit == "basement-kit" and .runtimeKit == "cloud-kit"
          and .archive == ("stackkits-" + .kit + "_" + .release[1:] + "_linux_amd64.tar.gz")
          and all(.sourceCommit, .publicCommit; exact("[0-9a-f]{40}"))
          and all(.archiveSha256, .windowsArchiveSha256, .indexSha256, .compatibilityManifestSha256,
              .useCaseCatalogSha256, .releaseNotesSha256, .installerSha256, .hostBootstrapSha256,
              .releaseChecksumsSha256; exact("[0-9a-f]{64}"))
        then [.release, .repository, .kit, .runtimeKit, .archive, .archiveSha256, .indexSha256,
              .compatibilityManifestSha256, .useCaseCatalogSha256, .sourceCommit, .publicCommit] | join(" ")
        else error("invalid StackKits release lock, run the verified repin") end
    ' "$1") || return 1
    # Values above cannot contain whitespace. Read data without evaluating shell code.
    IFS=' ' read -r STACKKIT_RELEASE_TAG STACKKIT_RELEASE_REPO STACKKIT_RELEASE_BOOTSTRAP_KIT \
        STACKKIT_RELEASE_KIT STACKKIT_RELEASE_ARCHIVE STACKKIT_RELEASE_ARCHIVE_SHA256 \
        STACKKIT_RELEASE_INDEX_SHA256 STACKKIT_RELEASE_COMPATIBILITY_SHA256 \
        STACKKIT_RELEASE_USE_CASE_CATALOG_SHA256 STACKKIT_RELEASE_SOURCE_COMMIT \
        STACKKIT_RELEASE_PUBLIC_COMMIT <<EOF
$stackkit_fields
EOF
    unset stackkit_fields
    export STACKKIT_RELEASE_TAG STACKKIT_RELEASE_REPO STACKKIT_RELEASE_BOOTSTRAP_KIT \
        STACKKIT_RELEASE_KIT STACKKIT_RELEASE_ARCHIVE STACKKIT_RELEASE_ARCHIVE_SHA256 \
        STACKKIT_RELEASE_INDEX_SHA256 STACKKIT_RELEASE_COMPATIBILITY_SHA256 \
        STACKKIT_RELEASE_USE_CASE_CATALOG_SHA256 STACKKIT_RELEASE_SOURCE_COMMIT STACKKIT_RELEASE_PUBLIC_COMMIT
}
