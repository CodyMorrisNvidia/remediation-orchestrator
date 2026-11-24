# Release Policy

This document describes how NVIDIA Remediation Orchestrator (NRO) is branched,
versioned, tested, published, and supported. The release manager coordinates QA,
reviews the candidate's check results, and publishes the approved revision.

## Experimental project and module lifecycle

NRO is Experimental and intended for evaluation. Interfaces, configuration,
and behavior may change incompatibly. This policy does not publish a release
or change earlier releases' terms.

The [module catalog](MODULES.md) lists each module and named family with its
lifecycle. Modules inherit Experimental unless they declare an override.
Experimental modules can change incompatibly. Stable modules are recommended
by maintainers under their documented conditions and guarantees. Deprecated
modules explain why they are deprecated and whether removal is scheduled.
They may remain as references for future replacements. Prerequisites describe
required external services, tools, credentials, and access.

A stable release tag records QA approval through the process below. It does
not promote Experimental modules to Stable or establish an SLA. The
maintenance window in this document identifies which release series receives
selected fixes. Read module prerequisites and release-specific compatibility
and migration notes before upgrading.

Every release's notes must state the project lifecycle and identify lifecycle
changes, breaking changes, migrations, and unavailable prerequisites relevant
to that release. The release workflow adds the project notice and module catalog
link to the reviewed version-specific notes. Maintainers review release-specific
lifecycle, compatibility, and migration information before approving the selected
candidate for promotion.

## TL;DR

- Deploy the latest stable `vX.Y.Z` tag from the current minor release series.
- Use `main` for ongoing development and `vX.Y.Z-rc.N` tags for candidate testing.
- The first RC tag creates branch `release/X.Y.Z`. Subsequent pushes to that branch
  create new RC tags and start candidate checks.
- QA approval happens outside GitHub. Only manual promotion publishes a release.
- Each patch version has its own branch. Published tags and branches stay fixed.
- Only the current minor series receives patches. Publishing a new minor release
  ends support for the previous series.

## Branches

A branch is an evolving line of work; a tag names a fixed commit. The `-rc.N`
suffix belongs to the tag, never to the branch name.

| Branch | Purpose |
| --- | --- |
| `main` | Reviewed development for future releases. |
| `release/X.Y.Z` | Fixes and QA for one specific release version. |

### Main Branch

Keep `main` releasable through normal review and CI. A passing commit on `main`
is not an externally approved release. Feature work belongs here; maintainers
or agents select the fixes that also need to reach a release branch.

### Release Branches

Pushing tag `vX.Y.Z-rc.1` at a reviewed commit on `main` creates branch
`release/X.Y.Z` at that commit. All candidates for that version share the branch
while QA and fixes advance it. Once the stable tag is created, leave the branch
unchanged, even if GitHub release publication still needs to be retried.

Patch versions use separate branches. For example, `release/0.11.0` and
`release/0.11.1` each have their own candidate cycle and final tag. Create a
maintenance-patch branch from the previous stable tag before applying its fixes.

### Tag Naming

Versions use `vX.Y.Z`: `X` is the major version, `Y` the minor version, and `Z`
the patch version. The candidate number `N` starts at 1 for each version.

- **`vX.Y.Z-rc.N`** identifies a release candidate, such as `v0.11.0-rc.2`.
  RC tags start candidate checks; they do not publish GitHub prereleases.
- **`vX.Y.Z`** identifies a stable release, such as `v0.11.0` or `v0.11.1`.
  Manual promotion creates this tag at the approved candidate's exact commit
  and publishes its GitHub release. Stable tags are SSH-signed annotated tags.

Never move or reuse a release tag for a different commit.

## Release Cadence

[Governance](GOVERNANCE.md#releases) sets a planning target of at least one minor
release per quarter. Patch releases ship as fixes warrant them; security releases
ship after coordinated disclosure and validation. These are planning guidelines,
not a fixed QA duration or delivery SLA.

Record the source revision, configuration, and scope for each validation run.

Minor releases undergo QA of the application as a whole. Patch-release QA focuses
on the fix and affected behavior, with scope based on severity and risk. Every
published release goes through external approval.

### Minor Releases

1. Select a reviewed commit on `main` that contains the release workflows and
   confirm its CI results.
2. Push tag `vX.Y.0-rc.1` at that commit. **Release** creates branch `release/X.Y.0`
   and starts candidate checks.
3. QA tests that tagged revision. Apply selected fixes to the release branch and
   test subsequent RCs until a candidate is approved.
4. Manually promote the approved RC to stable tag `vX.Y.0` and its GitHub release.

### Patch Releases

Start each patch from the previous stable tag in the supported minor series. For
example, after `v0.11.0`:

1. Create branch `release/0.11.1` from tag `v0.11.0`.
2. Apply the selected fixes, normally through reviewed PRs with passing CI.
3. Push tag `v0.11.1-rc.1` at the resulting commit. Candidate generation waits
   until this first tag exists; **Release** starts checks for that candidate.
4. Complete QA and manually promote an approved RC to `v0.11.1`.

A new branch created automatically from an initial RC must start at a commit on
`main`. Creating a maintenance branch first allows it to carry selected fixes
from the previous stable revision instead.

### Changes During QA

Maintainers or agents manage cherry-picks and release-branch changes. Merge changes
into `main` first where applicable. These workflows do not open backport PRs.
Maintainers decide which changes belong in the release, including features and
breaking changes, and review compatibility and migration needs before promotion.

After `rc.1` exists, **Release candidate** creates the next sequential RC tag for
each new release-branch revision delivered by a push. Commit titles, PR metadata,
and changed file paths do not determine eligibility. Documentation-only and
test-only pushes also create candidates. A push containing several commits creates
one candidate at its tip; retrying the same revision reuses its existing tag.

Each generated tag starts candidate checks. For example, two changes merged
separately can produce `v0.11.0-rc.2` and `v0.11.0-rc.3`. Maintainers may
also push RC tags explicitly. Candidate checks require the preceding RC number
to exist and be an ancestor. An invalid sequence fails the workflow after the
tag is pushed.

### Candidate Checks

Every RC starts **CI**, **Helm**, **MiniSlurm**, **Dependency license check**,
**Apache license headers**, **Secret Scan (Pulse)**, and **CodeQL**
against its tag. Together these run the build, tests, Gazelle/tidy, license
checks, secret scan, and CodeQL analysis on the candidate revision.

Follow the individual runs in Actions. Success of the dispatching job means the
checks were started, not that they passed. Review outstanding security findings;
a successful or skipped scan does not establish that there are no findings.
Checks do not replace QA, and no candidate run publishes a GitHub release.

### Preparing release notes

Every stable release requires `release-notes/vX.Y.Z.md` in the selected
candidate. For example, `v0.12.0-rc.2` publishes `release-notes/v0.12.0.md`.
Notes may be drafted and reviewed in any tool; publication reads only the
committed Markdown file.

1. Copy the finished draft into the version's file. Summarize user-visible
   changes and any upgrade actions, prerequisites, or known limitations that
   apply. Use absolute links so references work on the GitHub release page.
2. Submit the file through the normal reviewed PR process, before the first RC
   or during release-branch stabilization. Keep earlier versions' files unchanged.
3. Select an RC that contains the final notes and obtain approval for that
   revision and its notes. A notes-only commit on the release branch creates
   another RC, just like a code change.
4. Run **Release** with that RC tag and `promote=true`, as described below.

Use whatever Markdown headings suit the release. Omit `Project lifecycle` and
`Promotion`: the workflow adds those sections before the reviewed text. Put
one-time context in the notes itself; for `v0.12.0`, explain that this is the first
public release and continues the earlier private version sequence. Maintainers
review Markdown content and rendering; the script does not parse it.

Candidate checks validate the file when present, before starting the other CI
workflows. A missing file is allowed during stabilization, but promotion requires
a nonempty regular file. There is no fallback to generated notes. The complete
release body must fit the publication action's 124999 UTF-16 code-unit limit;
oversized bodies fail before stable-tag creation.

Later edits on `main` or a newer release-branch tip do not change the selected
RC's notes. Before the stable tag is created, revise them by committing the edit
and approving a new RC. Once that tag exists, follow
[Retry and Recovery](#retry-and-recovery); never move an existing tag.

### Final Publication

Run **Release** from the default branch with `tag=vX.Y.Z-rc.N` and `promote=true`.
This manual action records that QA approval was obtained outside GitHub. The
`release-signing` environment separately requires maintainer approval for signing.

The selected RC must belong to the matching release branch; it need not be the
latest RC. The workflow records its SHA before entering the release queue and
rejects a moved tag or an already published version. It creates stable tag
`vX.Y.Z` at that exact SHA, never at an implicitly selected branch tip.

The GitHub release contains an explicitly generated source archive, checksums,
a signed CycloneDX source dependency SBOM, signed provenance, and the selected
version's notes. The workflow reads the notes from the approved
source SHA and prepares the complete body before creating the stable tag.
Trusted workflow helpers come from the default branch. The body includes an
Experimental project notice and a Promotion section recording the approved RC
tag, source SHA, and promotion-run URL. See
[SECURITY.md](SECURITY.md#release-dependency-sbom) for the SBOM's coverage.

Archive and SBOM generation use the approved commit. The workflow runs from
`main` and pins its trusted helper checkout to that workflow's commit, independently
of the candidate. It signs the final files with keyless Cosign, verifies every
signature and provenance subject, then creates and verifies an SSH-signed stable
tag. It checks GitHub's signature verification for the first RC commit and every
commit introduced on the release branch through the approved SHA. A failed or
unsigned commit blocks promotion. Signing such a commit changes its SHA: the
publisher cannot repair it, preserve the approved SHA, and meet the signed-commit
requirement at the same time. Obtain a newly approved signed candidate history or
an explicit policy exception before proceeding; never rewrite approved history
as part of publication.

The release stays a draft during upload. Before publishing, the workflow downloads
all draft attachments, rejects missing or unexpected assets, and repeats signature,
checksum, source-SHA, candidate-tag, and provenance-subject verification. Any failure
leaves the draft unpublished. Retries regenerate and replace the complete asset
set and body, reuse and reverify the same signed tag, and reject conflicting,
lightweight, unsigned, or untrusted existing stable tags. No retry moves a tag.
An unexpected attachment must be investigated and removed from the draft before
retrying; it is never silently included in a signed release.

### Signed assets and consumer verification

Exactly these four files have a corresponding `<filename>.sigstore.json` bundle:

- `nro-source.tar.gz`: `git archive` of the approved SHA, with a versioned prefix.
- `nro-source-sbom.cdx.json`: the CycloneDX source dependency inventory.
- `SHA256SUMS`: SHA-256 digests of the archive and SBOM.
- `provenance.json`: an in-toto statement with SLSA v1 provenance for those three files.

The bundles are verification evidence, not recursively signed payloads. Release
notes are presentation metadata; the selected candidate's reviewed notes remain
in the signed source archive. GitHub's automatically generated **Source code
(zip)** and **Source code (tar.gz)** links are separate, unsigned archive products.
They are not the signed `nro-source.tar.gz`, are not in `SHA256SUMS` or provenance,
and must not be substituted for it. Consumers requiring authenticated archive
bytes must download the explicit asset. The signed Git tag authenticates the Git
revision, not GitHub's generated archive bytes. No binaries or images are published.

With GitHub CLI, Cosign v3.0.2, and `sha256sum` installed, run from a trusted
clone of main with no existing `release-assets` directory (change `version`
to the release being verified):

```sh
version=v0.12.0
repo=dsx-ai-factory/remediation-orchestrator
mkdir release-assets
cd release-assets
gh release download "$version" --repo "$repo"
for name in nro-source.tar.gz nro-source-sbom.cdx.json SHA256SUMS provenance.json; do
  cosign verify-blob \
    --bundle "$name.sigstore.json" \
    --certificate-oidc-issuer https://token.actions.githubusercontent.com \
    --certificate-identity https://github.com/dsx-ai-factory/remediation-orchestrator/.github/workflows/release.yml@refs/heads/main \
    "$name" || exit 1
done
sha256sum --check SHA256SUMS
```

The identity is `release.yml@refs/heads/main`, because promotion runs on main;
it is independent of the source RC and stable tag. Never replace it with a
wildcard or `@refs/tags/...`. A repository or workflow rename is a signing identity
migration requiring consumer notification and a supported-release transition.

Verify the native Git tag separately. Obtain the approved release signer's public
SSH key and fingerprint from the maintainers through a trusted channel, and save
its allowed-signers entry as `../allowed_signers` before running:

```sh
git fetch origin "refs/tags/$version:refs/tags/$version"
git -c gpg.format=ssh -c gpg.ssh.allowedSignersFile="$PWD/../allowed_signers" verify-tag "$version"
git rev-parse "$version^{commit}"
```

Compare that commit with the approved source revision in the release notes.
The source revision in provenance, not the main workflow commit, is the revision
to build. After the signature checks above, repeat the publisher's provenance and
exact-asset checks using the trusted helper from your main checkout:

```sh
approved_sha=$(git rev-parse "$version^{commit}")
candidate=$(python3 -c 'import json; print(json.load(open("provenance.json"))["predicate"]["buildDefinition"]["externalParameters"]["candidate"])')
git fetch origin "refs/tags/$candidate:refs/tags/$candidate"
test "$(git rev-parse "$candidate^{commit}")" = "$approved_sha" || exit 1
APPROVED_SHA="$approved_sha" RELEASE_TAG="$candidate" \
  ASSET_DIR="$PWD" GITHUB_OUTPUT=/dev/null \
  python3 ../.github/scripts/release.py verify
```

### Source provenance

This is source-packaging provenance, not a claim of SLSA Build Level 3 or evidence
about a compiled binary. The build type is this section's URL. The recipe archives
the approved Git tree, inventories source dependencies with Trivy, and computes
checksums. The statement subjects bind the archive, SBOM, and checksum bytes.
External parameters identify the approved candidate tag and source SHA;
`resolvedDependencies` identifies the source repository and commit. The builder
is the exact main release workflow identity. Run metadata records the GitHub run
and attempt; `trusted-workflow` records the main workflow/helper commit separately.
Cosign signs the final statement as a blob using the same identity and transparency
infrastructure as the other assets. The publisher verifies its signature, subjects,
and candidate binding before publication.

The candidate must contain a regular `MODULES.md` file before a new stable tag
is created. When retrying an older tag without that file, the catalog link uses
the trusted workflow helper revision; it describes that revision rather than
the older release.

## Which Version Should I Use?

| Goal | Revision |
| --- | --- |
| Deploy a supported release | Latest stable tag in the current minor series. |
| Test a candidate with QA | The specific RC tag selected for that QA cycle. |
| Develop or evaluate unreleased changes | A reviewed commit on `main`. |

Use the source revision named by the tag when reproducing a release issue.
A branch tip can advance during QA and may differ from the tested candidate.

## Support Policy

NRO supports the latest stable minor series (`X.Y`) through its latest patch
(`Z`). Selected bug and security fixes ship as new patch releases in that series.
New features ship in a future minor release.

When a new minor release is published, the previous series becomes end-of-life
(EOL) and receives no further patches. For example, `v0.12.0` ends support for
`v0.11.*`. There is no separate long-term maintenance tier; users of an older
minor series should upgrade to the current series to receive fixes.

Support applies to the minor series, not to an indefinitely maintained branch.
A published `release/X.Y.Z` branch stays fixed; supported fixes go into the next
patch version's branch and candidate cycle.

## Backward Compatibility

Follow [Governance](GOVERNANCE.md#releases) for versioning and migration guidance.
Release notes identify breaking changes and explain migration when behavior or
public interfaces change incompatibly. Maintainers review feature
and breaking changes during release-branch stabilization; candidate automation
does not infer compatibility from commit titles.

[Deprecated public interfaces](GOVERNANCE.md#deprecation-and-project-retirement)
receive migration guidance. State the removal release when one is scheduled.
Otherwise, state that no removal release is scheduled. Preserve the
interfaces needed to replay recorded workflow histories. When practical, removal
waits for the next major version.

## Maintainer Operations

### Repository Setup

Activate this process after the upstream source-authority handoff. The generated
distribution remains governed by its existing contribution policy. Apache source
preparation does not announce public availability. Earlier evaluation-only
releases must continue from pre-conversion revisions with their original terms.

- Enable GitHub Actions and allow the actions referenced by the release and CI
  workflows. Automation uses the built-in `GITHUB_TOKEN`; no additional release
  token is required. Existing CI credentials are still needed. Native tag signing
  additionally requires the protected SSH signing secret described below.
- Protect `main` and `release/**` with required signed commits, reviews, and existing CI checks. Allow
  release-branch creation before checks have run on the new branch.
- Protect release tags against updates/deletions. Creation rules must allow
  maintainers to push RC tags and workflows to create release branches and tags.

#### Signing prerequisites

Before enabling publication, maintainers must configure and record:

- A `release-signing` environment restricted to protected `main`, with required
  NVIDIA maintainer approval and prevention of self-approval. Store the native
  tag-signing private SSH key as environment secret `RELEASE_TAG_SSH_KEY`. Store
  its trusted public-key entry as repository variable `RELEASE_TAG_ALLOWED_SIGNERS`
  (for example `signer@example.com ssh-ed25519 <public-key>`). Set repository
  variable `RELEASE_TAG_SIGNER_EMAIL` to the signing account's verified email;
  use that same email as the allowed-signers principal. Publish that
  public key and fingerprint through a trusted maintainer channel. Consumers
  need the public entry, never the private secret. Use a dedicated approved
  release identity; register its public signing key with the owning GitHub account.
- Protect `.github/workflows/`, `.github/scripts/release.py`, and signing identity
  configuration with required CODEOWNERS review by NVIDIA maintainers. Protect
  `main`, `release/**`, and release tags against force updates and deletions;
  permit only the approved release actors to create stable tags. Do not grant
  signing secrets or OIDC permissions to untrusted PR jobs. Permit `contents: write`
  for tag/draft publication and `id-token: write` for the promotion job only.
- Accept the exact repository/workflow identity above for the supported artifact
  lifetime. If a shared corporate identity, non-NVIDIA workflow approval, a
  repository move, or an ecosystem-native signature changes that assumption,
  obtain Product Security/Secure Signing approval for the replacement approach.
- Record the release scope, nSpect/release evidence, responsible owner, expected
  issuer/identity, approved SSH fingerprint, approval, and successful signing and
  verification run. Existing unsigned release-branch commits are a release
  blocker even when the final tip is signed. Existing lightweight RC tags remain
  immutable internal candidate selectors; they are not published releases or
  artifact signatures. New published stable tags must be native signed tags.

Keyless artifact signing does not replace native Git tag signing. The signing
requirements cover release commits, published tags, every distributed payload,
and the CycloneDX SBOM. RC signing parity and the broader branching/cadence
recommendations are not prerequisites for this source-only publication change;
RCs continue to dispatch validation without publishing assets.

Candidate checks use explicit dispatches with `actions: write`, rather than
relying on workflow-created branch or tag pushes to trigger another workflow.

### Retry and Recovery

Candidate preparation, automatic RC creation, and promotion share a queue that
allows one job at a time. Candidate selection and dispatched CI runs stay outside
that queue.

- Run **Release** from the default branch with an existing RC `tag` and
  `promote=false` to retry preparation and check dispatches. Matching refs are
  reused; an advancing release branch is never reset. A retry may start additional
  CI runs for the same tag.
- Rerun **Release candidate** on its release branch to recover tag creation or
  check dispatches. An existing RC tag at that commit is reused. Stale events
  cannot number a candidate behind the latest RC.
- Retry manual promotion with the same RC if stable-tag creation succeeded but
  publication failed. The stable tag closes the candidate cycle and must keep
  pointing to that RC. Retries replace the draft body, including any manual edits.
  For wording-only corrections, finish the retry and then edit the published
  GitHub release notes; another promotion is rejected after publication. If the
  corrected notes must be included in the committed source, prepare a new release
  version instead.
- A conflicting existing tag fails. Resolve the version choice rather than
  moving a release tag.
