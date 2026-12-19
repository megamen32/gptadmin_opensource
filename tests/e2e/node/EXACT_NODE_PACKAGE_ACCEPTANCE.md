# Exact Linux amd64 Node package acceptance, v1251 to v1260

This manual GitHub workflow is independent of normal CI and publication.
Dispatch only for the selected **exact intended release source SHA** after
its tracked `VERSION` becomes `1260`. The current local private candidate
with `VERSION=1251` is deliberately not eligible; no numeric build override
can produce a publication receipt here. The dispatch ref must contain this
workflow and the intended public/export tree must be clean. The historical
v1251 package and pinned digest are unchanged.

On a disposable hosted Ubuntu 24.04 x64 runner, budget **30 minutes total**,
with **18 minutes** for the standard package builder and **5 minutes** for
manifest verification and the two controller invocations. Each invocation
runs both socket-activated and process-owned modes. The application still
uses the original 3-second hold/first-read deadline; runner time is not a
license to retry a request or weaken that invariant. The fixture checks
authenticated public MCP, the same prewarmed process, the first old receipt,
one execution effect, and rollback when the candidate's public proof is
deliberately rejected. It does not claim ordered-reader, cross-fleet,
non-Linux, installed host service, or signing acceptance.

On success only, upload the original standard archive, original SHA-256
sidecar and acceptance JSON as one `exact-node-linux-amd64-<source>` Actions
artifact from the accepted run, retained seven days. The packager is not
called again for the acceptance checks. A future publication path must pin
that run and artifact, confirm its successful trusted workflow/source and
receipt, recheck every retained byte/manifest, and publish those same
archive bytes. It must not infer acceptance from the artifact name, build
a replacement, or use this unsigned acceptance output as authorization to
publish. Existing release and signing workflows are deliberately unchanged.
