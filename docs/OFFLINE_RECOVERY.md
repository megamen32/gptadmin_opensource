# Offline recovery of encrypted local holds

The private maintenance toolkit supports an interactive GnuPG passphrase mode
for its encrypted local-hold archives. It can restore the two included SQLite
databases and authorization JSON without a running Hub, vault or network. It is
not a complete operating-system, identity or machine backup.

The toolkit is private and is not included in this public source mirror. Its
operator must use the exact verified private revision and instructions, a trusted
Linux recovery environment with a private tmpfs and no disk-backed swap, and
separate owner-controlled encrypted archive and key-envelope files. Keep the
passphrase separately, with an independent offline backup. Do not put secrets in
commands, logs or chat, or delete original recovery material before a successful
independent restore. A synced login passkey is not an archive-decryption key.

An isolated synthetic test verifies interactive passphrase use, incorrect
passphrase and corruption rejection, and restoration of SQLite and JSON. It does
not establish that any particular production archive is complete or recoverable.
