# Remediation Orchestrator docs

<a id="maestro-docs"></a>

This site is built with Fern. Fern configuration is in `fern/`, and the pages are in `docs/docs/`.

The public module contains reviewed product documentation. New pages, static
downloads, screenshots, and generated module references require explicit inclusion
in the projection's documentation scope. Unreviewed files block export until they
are reviewed or moved outside the public module. Examples must use capabilities shipped
in the projection, generic identifiers, and placeholder credentials. Keep
deployment-specific procedures and private script references out of that scope.

Separate documentation by audience:

- Product documentation covers module contracts, generic examples,
  authentication behavior, safety warnings, and supported deployment requirements.
- Internal operational documentation covers environment configuration, private
  integration contracts, deployment policy, approvals, and incident response.
- Internal engineering documentation covers classification evidence,
  compatibility blockers, and internal publication administration.

Keep internal procedures in the internal operations wiki. Internal pages should
link to shared product guides instead of duplicating them. Reviewed product pages
are projected as whole files; do not embed sections that require removal during
projection. Exclusion from the current documentation release does not establish
that a guide is confidential. Review excluded guides separately before publishing
them. Use generic identifiers and placeholder credentials in all examples.

Add or edit pages in `docs/docs/` and list each page in `docs/docs/index.yml`, which holds the site navigation. Change `fern/docs.yml` only for site-wide configuration such as hosting, theme and branding.

Page links within this repository use paths relative to the current page, with the file extension, so they also work when browsing the source. Fern pages are MDX: escape `{` and `<` in prose, put placeholders such as `<name>` in backticks, and use `<Note>`, `<Warning>` and `<Accordion>` instead of Docusaurus admonitions and `<details>`.

Do not edit generated content: the Starlark reference (`docs/docs/reference/starlark/`), the Helm manuals (`docs/docs/deployment/helm/`), their navigation between the `# BEGIN generated` and `# END generated` lines of `docs/docs/index.yml`, and the REST API specification (`fern/apis/rest/openapi/openapi.json`). They are committed so the Fern CLI reads the repository directly. Bazel generates them and does not build the site:

```sh
bazel run //docs:sync
```

The Documentation workflow runs the same command and fails when the committed files differ. Run it after changing the Go module documentation, `docs/starlark_reference_modules.toml`, a Helm guide, the Helm inventory, or the REST API annotations, and commit the result.

- The Starlark reference comes from the module documentation in the Go source. It uses the `StarlarkMember`, `StarlarkParams` and `StarlarkParam` components in `fern/components/`, styled with inline styles; `fern check` does not render them, so preview the pages after changing a component. `docs/starlark_reference_modules.toml` lists the modules and their configuration.
- The Helm pages come from the [canonical Helm guides](../helm/) listed in the [publication inventory](helm_docs.json); edit those guides instead. An inventory `page` is a route below `deployment/helm/`: one or more slash-separated kebab-case segments, such as `index` or `quick-start/local-k8s`. Inventory order sets the order within each section; keep each group's pages together. Pages directly under `quick-start/`, `configuration/`, `operations/` and `reference/` appear in the Quick Start, Configuration, Operations and Reference sections, in the order of each section's first page. The generator rewrites only real Markdown link destinations and escapes prose that MDX would read as code. Code and block HTML stay as written, except that `<details>` becomes an accordion.
- The REST API specification comes from the swagger document that `//sdk/docserver:swagger` produces.

To check the site, install the Fern CLI (`npm install -g fern-api@latest`; the CLI is intentionally unpinned) and run these from the repository root:

```sh
tools/check-docs-mdx docs/docs fern
tools/check-docs-paths --allow '../docs/docs/index.yml' docs/docs fern
cd fern
fern check
fern docs md check
fern docs broken-links
```

The Documentation workflow runs these too, plus `.github/scripts/check_docs_scope.py`, which compares the generated reference and every URL host with `docs/public-scope.json`.

To preview the pages locally, run `fern docs dev` from `fern/` and sign in with `fern login`, or set `FERN_TOKEN`, to get the NVIDIA theme. Publishing needs a `FERN_TOKEN` secret and the documentation operations setup for the `docs.nvidia.com` route; the workflow in this repository checks the documentation and does not publish it.
