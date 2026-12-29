---
{"schema":1,"id":"AIRA-427","project":"aira","title":"aira-intel: one credential-key rule for secret masking, whole-file key masking, deny-list gaps","status":"in-review","kind":"bug","severity":"P2","assignee":null,"milestone":null,"labels":["intel"],"hold":false,"relations":[]}
---
Seven findings of docs/plans/2026-12-28-intel-v059-review-notes.md (`redact/*`). What names a credential was written
down four times (three text patterns and the structured masker), and slices were cut before they were masked.

## Design

1. `is_credential_key` is the only place that says whether a key names a credential. It splits any spelling into words.
   The text masker (`key separator value`) and `redact_json_value` both ask it. The key lists in three patterns and
   `is_sensitive_field_key` are deleted.
2. An unquoted value is read by file type (`TextKind`): in source code it is usually a name, everywhere else it is the
   value. Logs and messages count as text.
3. `redact_slice` masks private keys in the whole file and then cuts the lines. Every slice reader uses it.
4. Ledger front matter is parsed first and masked by key; the fallback to unmasked text is deleted.
5. `query_structured` masks the parsed document once, before the selector runs. A match has lost its key (`$.db.*`), so
   masking matches one by one missed them; a filter now also compares with the masked value.
6. The deny list compares whole names, so `id_rsa_test.go` is indexed and `terraform.tfvars` is refused.

Masking stays best effort. The limits are in the comment at the top of `redact.rs` and in docs/guide/code-intel.md.
