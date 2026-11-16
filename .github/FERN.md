# Fern documentation publishing

The canonical guides remain in `docs/docs/`, Helm manuals in `helm/`, and API
documentation in Go source. GitHub Pages continues to render them with
Docusaurus during the transition. `bazel run //docs:sync` exports the same
public inputs into `fern/pages/`, updates `fern/index.yml`, and refreshes the
REST API specification. Commit those generated outputs; edit their sources.

The Fern overview and navigation template are authored in `fern/overview.mdx`
and `fern/index.template.yml`. Shared branding and the legal footer come from
`global-theme: nvidia`. Custom reference components live in `fern/components/`.

## Validation

From the standalone repository root:

```sh
bazel run //docs:sync
npm install -g "fern-api@$(node -p "require('./fern/fern.config.json').version")"
bash docs/check-fern.sh
```

The Documentation workflow checks both Pages and Fern, including whether the
committed export is current. The publishing workflow generates from the exact
revision it publishes, then checks that tree with the default branch's
validators, public scope policy, and CLI pin. No publishing token is passed to
validation.
Check the NVIDIA organization's supported CLI range with `fern org get` before
updating the pinned version. Verify components in both light and dark themes.

## Local theme preview

From the application root, install the pinned CLI as above, then authenticate
with an account that can access the configured Fern organization before starting
the preview:

```sh
fern login
fern docs dev --port 3001
```

Open `http://localhost:3001/remediation-orchestrator/getting-started`. If the
preview was already running before login, stop and restart it. Confirm the log
says `Applied global theme "nvidia"`. Without authentication, Fern skips the
shared theme and shows default branding, which can include purple accents and
a text logo. A successful `fern check` does not verify the rendered theme.

The shared theme provides NVIDIA Sans, the light and dark NVIDIA logos, a green
accent (`#76B900`) in both modes, white and black page backgrounds, and the legal
footer. Its page, sidebar, and content widths are 1376, 248, and 812 pixels.
Compare the header, search, navigation, page actions, and table of contents with
the published [Infra Controller](https://docs.nvidia.com/infra-controller/documentation/home),
[NemoClaw](https://docs.nvidia.com/nemoclaw/user-guide/openclaw/home), and
[Dynamo](https://docs.nvidia.com/dynamo/) sites. Keep shared branding in the
global theme; do not copy its assets or add local color overrides.

## Authenticated staging

Create a `docs-preview` GitHub environment and put the authenticated Fern
organization's API key in its `FERN_TOKEN_PREVIEW` secret. Configure the
environment's allowed branch as the default branch. Set the repository variable
`DOCS_FERN_PREVIEW_ENABLED=true` after this setup is complete.

Default-branch pushes then update one stable preview named
`remediation-orchestrator-staging`. Manual preview runs use the same ID. These
runs retain `organization: nvidia-authed`; viewers must authenticate. The Fern
CLI prints the preview URL in the job log. The `--preview` flag alone does not
provide authentication; the target organization does.

GitHub Pages has its own visibility settings and remains controlled by
`DOCS_PAGES_ENABLED`. Changing Fern settings does not alter Pages access.

## Production activation

Production is disabled unless `DOCS_FERN_PRODUCTION_ENABLED` is exactly `true`.
Before setting it:

1. Obtain the documentation owners' review and arrange the
   `docs.nvidia.com/remediation-orchestrator` route to the Fern origin.
2. Verify the NVIDIA theme, content structure, generated references, downloads,
   redirects, and authenticated staging. Account for private documentation
   separately; it must not be added to the public export.
3. Create the `docs-production` environment with required reviewers and allow
   only default-branch workflow runs. Store the public Fern organization's API
   key in its `FERN_TOKEN` secret. Keep it out of repository-wide secrets.
4. Enable production only when the product's public release is approved.

Run **Publish Fern documentation** from the default branch, select
`production`, and enter a reviewed tag such as `v1.2.3` or `docs-v1.2.3-1`.
Three- and four-component release versions are accepted. The workflow verifies
the tagged commit belongs to default-branch history and preserves the current
validators before checking out that exact commit. Generation and freshness
checks use the tag; validation uses the preserved checkers and policy against
the tagged content. Preview and production deployments are
serialized. Neither a merge nor a tag push automatically publishes production.

Only the publishing step receives the Fern token. For production it changes the
organization to `nvidia` in the temporary checkout and runs `fern generate
--docs` for the configured instance. Fern hosts the build; NVIDIA's routing
serves it through the approved custom domain.

## Retire Pages after launch

Once the production URL is verified, update documentation links and disable
`DOCS_PAGES_ENABLED`. Replace or unpublish the existing Pages deployment through
the repository settings; disabling a workflow does not remove deployed content.
Remove the Pages workflow in a follow-up change. Keep the Docusaurus build,
Docusynx plugin and publishing targets until consuming workspaces have verified
and accepted replacements for their internal documentation. Retire shared build
support and dependencies only after those consumers no longer need them. Keep
the source guides and Fern generation inputs.
