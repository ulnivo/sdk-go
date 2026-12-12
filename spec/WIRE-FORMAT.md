# Ulnivo wire format (encryption), version 1

Status: written from the audited code on 2026-12-10, together with [`vectors.json`](vectors.json). Free service, no promises: the format may change, but a change adds a new version byte and new vectors and keeps the old ones, so existing data stays readable.

This document describes every byte that the browser and any other client (the desktop app, an SDK) must produce and accept so that the data the server stores can be opened. Everything here is standard cryptography; the parts that are ours are the byte layouts, the texts that are authenticated and two text encodings, which is why they are written down byte for byte. **You do not need to read the TypeScript to implement this.** If you do, the code and this document must agree; when they do not, the vectors decide and this document is wrong.

The server never sees a password, a key or a plaintext name. It stores sealed bytes and checks only their shape.

## 0. Conformance

An implementation is **conformant** when it passes every group of [`vectors.json`](vectors.json) (section 14). Passing the vectors is the definition; reading this document is the way to get there.

Reading rules for the rest of the document:

- `‖` is concatenation. `u32be(n)` is `n` as 4 bytes big-endian, `u64be(n)` as 8 bytes big-endian.
- `len(x)` is the length of `x` in bytes. Texts are UTF-8 unless a section says otherwise.
- "Refuse" means: stop with an error and return no data. A reader never returns partly opened data.
- All key, nonce and salt bytes come from the operating system's cryptographically secure random generator, never from a seeded or time-based generator.

## 1. Primitives and constants

| Name | Value |
| ---- | ----- |
| Cipher | AES-256-GCM, 12-byte nonce, 16-byte tag, tag appended to the ciphertext |
| Key size | 32 bytes everywhere (file, folder, tag, account, organization and recovery keys) |
| Password hash | Argon2id (RFC 9106), version 0x13 (19), output 64 bytes, no secret, no associated data |
| Key derivation | HKDF-SHA256 (RFC 5869), **empty salt** |
| Key agreement | ECDH on P-256; public key = uncompressed point, 65 bytes (`0x04 ‖ x ‖ y`); the shared secret is the 32-byte x coordinate |
| Text encodings | base64url without padding (RFC 4648 section 5); Crockford base32 for recovery keys (section 9) |

"Empty salt" in HKDF is RFC 5869's "not provided": the salt is a string of 32 zero bytes (the hash length). A library that distinguishes a missing salt from an empty one gives the same result in both cases; the vectors prove it.

## 2. What wraps what

```
password ──NFKC, Argon2id, HKDF──► authSecret (sent to the server, as base64url, in place of the password)
                              └──► wrappingKey ──wraps──► account key (32 random bytes)
recovery key (32 random bytes, shown as text once) ────wraps──► account key (second copy)
account key ──wraps──► private key (ECDH P-256 scalar)
account key ──wraps──► file keys, folder keys and tag keys of the personal drive
organization key (one per organization and key version) ──wraps──► the same three kinds in an organization drive
file key ──seals──► every chunk of the file, and the file's metadata
folder key ──seals──► the folder's name;   tag key ──seals──► the tag's name and color
organization key ──sealed to each member's public key──► sealed organization key (section 11)
```

The key that wraps the file, folder and tag keys of a drive is called the **drive key**: the account key for the personal drive, the organization key of the item's `keyVersion` for an organization drive.

## 3. Randomness and identifiers

- File key, folder key, tag key, account key, organization key, recovery key: 32 random bytes each.
- Salt: 16 random bytes for new accounts.
- File nonce prefix: 8 random bytes per file.
- Wrapping and metadata nonces: 12 random bytes per operation.
- **Identifiers** (file id, folder id, tag id, user id) are the texts the server issued, used exactly as received (UTF-8, no change of case or form). They are authenticated, never stored in the sealed bytes.

## 4. Password to keys

### 4.1 Normalization (NFKC)

1. The password must not be empty. Refuse an empty password.
2. Convert the password to Unicode **normalization form NFKC**.
3. Encode as UTF-8. These bytes are the Argon2id input.

Why: the same visible password can be different code points (`é` typed as U+00E9 on Windows, often as `e` + U+0301 on macOS). Without this step two devices would derive different keys from the same password. NFKC (compatibility folding) also folds full-width letters, ligatures and similar. Plain ASCII passwords are unchanged by it.

Text that is not well-formed Unicode is refused, never silently repaired: a lone surrogate in a language with UTF-16 strings, or bytes that are not valid UTF-8 in a language with byte strings. Do **not** trim, case-fold, strip or otherwise change the password beyond NFKC.

Unicode versions: NFKC is defined per Unicode version; characters added to Unicode after an implementation's version are left unchanged by it. Two implementations with different Unicode versions could disagree only for such very new characters. This cannot be fully removed; use a current Unicode library.

### 4.2 Argon2id

`stretched = Argon2id(password = normalized bytes, salt, iterations t, memory m KiB, parallelism p, output 64 bytes)`

The settings are stored with the account and returned to the client before sign-in (`key-parameters`). New accounts use **t = 3, m = 65536 (64 MiB), p = 1** and a 16-byte salt. Do not "optimize" these down for phones or the JVM; 64 MiB is intended.

### 4.3 Bounds on settings received from a server

A client **must** check the salt and settings it receives from the server before it derives anything, and refuse values outside these ranges (inclusive):

| Value | Minimum | Maximum |
| ----- | ------- | ------- |
| Iterations `t` | 2 | 10 |
| Memory `m` (KiB) | 19456 (19 MiB) | 1048576 (1 GiB) |
| Parallelism `p` | 1 | 4 |
| Salt | 16 bytes | 64 bytes |

Values must be whole numbers. The floor stops a hostile or broken server from making password guessing cheap; the ceiling stops it from freezing the device. The `argon2Bounds` vectors list values on both sides of every limit. The check belongs where server data is received, not inside the Argon2 call itself (the vectors derive with smaller settings on purpose).

The server applies its own, wider limits when it stores settings (t 1 to 20, m 8192 to 1048576 KiB, p 1 to 16, salt 16 to 64 bytes). Clients must not rely on that.

### 4.4 Splitting the 64 bytes

```
authSecret  = HKDF-SHA256(ikm = stretched, salt = empty, info = "ulnivo/auth-secret/v1",  length = 32)
wrappingKey = HKDF-SHA256(ikm = stretched, salt = empty, info = "ulnivo/wrapping-key/v1", length = 32)
```

`info` is the UTF-8 text without any terminator. `authSecret` is sent to the server as `base64url(authSecret)` (43 characters) in the field called `password`; the server hashes it again. `wrappingKey` never leaves the client. Zero `stretched` after use.

## 5. Wrapped key (format version 2)

A 32-byte key encrypted under another 32-byte key.

```
wrapped = 0x02 ‖ nonce(12) ‖ AES-256-GCM(wrappingKey, nonce, plaintext = key(32), aad) ‖ tag(16)      = 61 bytes
aad     = 0x02 ‖ u32be(len purpose) ‖ purpose ‖ u32be(len identifier) ‖ identifier
```

`purpose` and `identifier` are UTF-8 texts that are authenticated but **not stored**: the reader must supply the same texts.

| Purpose | Wrapping key | Identifier |
| ------- | ------------ | ---------- |
| `account-key/password` | `wrappingKey` from the password | `base64url(account public key)` (87 characters) |
| `account-key/recovery` | the recovery key bytes | `base64url(account public key)` |
| `private-key` | the account key | `base64url(account public key)` |
| `file-key` | the drive key | the file id |
| `folder-key` | the drive key | the folder id |
| `tag-key` | the drive key | the tag id |
| `account-key/api-token` | `HKDF-SHA256(unlockPart, empty salt, info "ulnivo/api-token-unlock/v1", 32 bytes)` (section 5.1) | the API token id, lowercase |
| `organization-key` | reserved: valid in this format, but current clients use this text only inside the sealed organization key (section 11) | |

Note the `private-key` plaintext is the 32-byte P-256 private scalar (big-endian).

```
open(wrappingKey, wrapped, purpose, identifier):
    if len(wrapped) < 29 or wrapped[0] != 0x02: refuse          # 29 = 1 + 12 + 16
    nonce = wrapped[1..13];  ciphertext = wrapped[13..]
    return AES-GCM-open(wrappingKey, nonce, ciphertext, aad(purpose, identifier))   # refuse on tag failure
```

A key wrapped with the **master key format** (first byte `0x01`, used by the server for its own secrets) is never valid here. Refuse every first byte other than 2. A wrapped key that opens to something other than 32 bytes is not a key: refuse.

### 5.1 API tokens

A token text is `ulnivo_pat_<authPart>.<unlockPart>`; each part is 32 random bytes as base64url without padding (43 characters). The server is sent `Authorization: Bearer ulnivo_pat_<authPart>` only (never the dot or the unlock part) and stores `SHA-256(UTF-8 of "ulnivo_pat_" + authPart text)`. The account key is wrapped with the wrapping key derived from the unlock part, purpose `account-key/api-token`, identifier = the token id in lowercase (the client chooses the id, a version 4 UUID). Opening reverses it. The `apiTokens` vectors fix every value.

## 6. Chunks

A file is cut into chunks of the file's chunk size (the server states it; currently 16 MiB). Every chunk except the last has exactly that many plaintext bytes; the last has between 1 and that many; an empty file has **zero** chunks.

```
nonce(index)  = noncePrefix(8) ‖ u32be(index)                    # 12 bytes
aad(index, n) = u32be(len fileId) ‖ fileId ‖ u32be(index) ‖ u64be(n)    # n = plaintext length of this chunk
sealed        = AES-256-GCM(fileKey, nonce(index), plaintext, aad(index, n)) ‖ tag      # n + 16 bytes
```

- `fileKey` is the file's own random key; `noncePrefix` is the file's random 8 bytes (the server stores it and returns it with the file); `fileId` is the file id text.
- `index` starts at 0; the largest allowed is 4294967295 (2^32 − 1). **Never seal two different plaintexts with the same index under the same file key:** the nonce would repeat, which breaks AES-GCM. Keep the sealed bytes of a chunk if its upload has to be retried.
- Opening: `n = len(sealed) − 16`; a sealed chunk shorter than 16 bytes is refused. The plaintext length is part of `aad`, so a cut or extended chunk fails.

### Checks a reader makes around the chunks

The sealed metadata (section 7) holds `plaintextSize` and `chunkCount`; the server holds the stored size and chunk size. A reader refuses the file unless:

1. `chunkCount = ceil(plaintextSize / chunkSize)` (0 for an empty file);
2. stored size = `plaintextSize + 16 × chunkCount`;
3. every stored chunk except the last is exactly `chunkSize + 16` bytes and the last is between 17 and `chunkSize + 16` bytes;
4. every chunk opens, in order;
5. the opened chunks add up to exactly `plaintextSize`.

A damaged chunk may be fetched again (the stored bytes are the same each time); the reader gives up after a few tries.

## 7. Sealed metadata (format version 3)

The name and properties of a file, folder or tag, as JSON text sealed with the item's own key.

```
sealed = 0x03 ‖ nonce(12) ‖ AES-256-GCM(itemKey, nonce, UTF-8 JSON text, aad) ‖ tag(16)
aad    = 0x03 ‖ u32be(len purpose) ‖ purpose ‖ u32be(len identifier) ‖ identifier
```

| Item | Item key | Purpose | Identifier | JSON text |
| ---- | -------- | ------- | ---------- | --------- |
| File | the file key | `file-metadata` | the file id | `{"name","contentType","plaintextSize","chunkCount"}` |
| Folder | the folder key | `folder-metadata` | the folder id | `{"name"}` |
| Tag | the tag key | `tag-metadata` | the tag id | `{"name","color"}` |

The version byte (3) is separate from the wrapped-key version byte (2): the two formats can never be mistaken for each other. Minimum length 29 bytes; refuse any first byte other than 3.

JSON rules:

- **Writers** write the fields in the order shown, with no spaces, no HTML escaping, and escape quotes, backslashes and control characters as JSON requires. Go's JSON writer escapes U+2028 and U+2029 while browsers write them raw, so byte-identical output is not guaranteed for those two characters (readers parse, so both are fine); the vectors avoid them. Names are stored as given: **no Unicode normalization of the stored names** (the folder name hash of section 7.1 normalizes its own copy).
- **Readers must parse the JSON, not compare bytes**: field order, spacing and escaping of valid JSON do not matter, and unknown extra fields are ignored. After decrypting, the text must be valid UTF-8 JSON, an object, with the fields above: `name`, `contentType` and `color` are texts; `plaintextSize` and `chunkCount` are whole numbers from 0 to 2^53 − 1. Anything else: refuse.
- Sizes are JSON numbers; 2^53 − 1 is the largest accepted exactly.

### 7.1 Folder name hash

The server cannot read a folder name, yet two folders with the same name in one folder must be refused. The client therefore sends, with every new name, a **name hash**, and the server refuses two folders of one drive in one folder (or both at the top level) with the same hash. Files and tags have no name hash: their names may repeat.

```
indexKey   = HKDF-SHA256(ikm = driveKey, salt = empty, info = "ulnivo/folder-name-index/v1", length = 32)
normalized = NFC( lowercase( NFC(name) ) )                                  # as UTF-8 bytes
nameHash   = HMAC-SHA256(key = indexKey, message = normalized)              # 32 bytes, sent as base64url
```

- `driveKey` is the drive key of section 2 **of the folder's `keyVersion`**: the account key for the personal drive, the organization key of that version for an organization drive. The hash key therefore changes when an organization key is rotated, and the client sends a new hash for every folder together with its re-wrapped key (section 11, rotation).
- `lowercase` is the Unicode default full lowercase mapping, independent of language and locale (JavaScript `String.prototype.toLowerCase()`, Go `cases.Lower(language.Und)`), including the final sigma rule (`ΟΔΟΣ` becomes `οδος`) and `İ` becoming `i` plus U+0307. Case folding beyond that is **not** applied, so `ß` and `ẞ` differ in what they become (`ß` stays, `ẞ` becomes `ß`), and `STRASSE` and `Straße` are different names.
- The name is **not trimmed**: `releases` and ` releases ` are different names. Clients should trim what a person types before sealing it, as the web client does.
- The sealed name keeps the text as the person typed it (section 7): normalization only feeds the hash.
- An empty name or a name that is not valid UTF-8 is refused before hashing.
- **Finding a folder by name:** `GET /drives/{driveOwnerId}/folders?parentId=<folder id or root>&nameHash=<hash>` returns the folders with that hash (zero or one), so a client does not need the whole list.
- What the server learns: it cannot reverse a hash, but it sees which folders of a drive have equal names (in different folders too, because the folder is not part of the message), and it can test a guess only with the key, which it does not have.

The `folderNameHashes` vectors give the drive key, the name (hex of its UTF-8 bytes, so an editor cannot change how an accent is composed), the index key, the normalized bytes and the hash, for composed and decomposed accents, capitals, the final sigma, `İ`, `ẞ`, Korean text, names with spaces and a long name.

## 8. Account key material

Created once at registration, in the client:

```
accountKey   = random(32)
recoveryKey  = random(32)
(privateScalar, publicKey) = new ECDH P-256 key pair            # publicKey: 65 bytes
identifier   = base64url(publicKey)
wrappedAccountKeyByPassword = wrap(wrappingKey,  accountKey,   "account-key/password", identifier)
wrappedAccountKeyByRecovery = wrap(recoveryKey,  accountKey,   "account-key/recovery", identifier)
wrappedPrivateKey           = wrap(accountKey,   privateScalar, "private-key",         identifier)
```

(`wrap` is section 5, with the recovery key bytes used **directly** as an AES-256 key: it is full-entropy random, so no derivation is applied.) The server stores `salt`, the Argon2 settings, the three wrapped values and the public key. Sign-in: derive from the password (section 4), fetch the wrapped values, open `wrappedAccountKeyByPassword`, then `wrappedPrivateKey`. A wrong password makes the first open fail: that is how a wrong password is detected. Changing the password only re-wraps the account key under a new wrapping key and a new salt; the account key, recovery copy, public key and wrapped private key stay.

The `accountKeys` vectors give a complete set for a fixed password and fixed randomness, including one password typed with decomposed accents.

## 9. Recovery key text

The 32 recovery key bytes are shown as text, once, for the person to keep.

- Alphabet (Crockford base32, no I, L, O or U): `0123456789ABCDEFGHJKMNPQRSTVWXYZ`. **Not RFC 4648 base32.**
- Writing: take the 256 bits most significant first, append 4 zero bits (260 bits), cut into 52 groups of 5 bits, map each to a character, and insert `-` after every 4 characters: `ABCD-EFGH-…` (13 groups, 52 characters).
- Reading: uppercase ASCII letters, drop `-` and whitespace, read `O` as `0`, `I` and `L` as `1`. The result must be exactly 52 characters, each in the alphabet. Convert to 260 bits; the **last 4 bits must be zero** (so one key has exactly one text); the first 256 bits are the key. Anything else: refuse as "not a recovery key". There is no check symbol. A text that is a valid recovery key but does not open the account's `wrappedAccountKeyByRecovery` is "the wrong recovery key" (a separate case for the person).
- Input whitespace: implementations must ignore at least ASCII space, tab, carriage return and line feed; the vectors use only these.

## 10. base64url and share link keys

- **base64url**: RFC 4648 section 5 alphabet (`A–Z a–z 0–9 - _`), **no padding**. Writing is the standard algorithm. **Reading is strict**: any character outside the alphabet (including `=`, `+`, `/`, spaces and line breaks) refuses; a length of 1 modulo 4 refuses; leftover bits at the end must be zero, so one value has exactly one text. (Many libraries are lenient here; check yours against the `base64Url` vectors.)
- **Share link key**: the file key as base64url, 43 characters, placed after the `#` of the link (the fragment is never sent to the server). Reading: drop **one** leading `#` if present; the rest must be exactly 43 characters and decode, strictly, to 32 bytes. Anything else: "the link is incomplete or damaged". A client that opens a share also needs the file's `noncePrefix`, `fileId`, sealed metadata and chunk size, which the server returns; the metadata identifier is the file id.

## 11. Sealed organization key (format version 1)

An organization key sealed to one member's public key, so only that member's private key can open it. It is an ECIES-style construction; it is **not** HPKE or another named standard, so every part is listed.

```
sealed = 0x01 ‖ oneTimePublicKey(65) ‖ nonce(12) ‖ AES-256-GCM(sealingKey, nonce, organizationKey(32), aad) ‖ tag(16)      = 126 bytes

shared      = ECDH-P256(oneTimePrivateKey, recipientPublicKey)            # 32 bytes, the x coordinate
sealingKey  = HKDF-SHA256(ikm = shared, salt = empty,
                          info = "ulnivo/organization-key-seal/v1" ‖ oneTimePublicKey(65) ‖ recipientPublicKey(65),
                          length = 32)
aad         = 0x01 ‖ u32be(len "organization-key") ‖ "organization-key"
                   ‖ u32be(len identifier) ‖ identifier ‖ u32be(keyVersion)
identifier  = base64url(recipientPublicKey)                                # 87 characters
```

- A fresh one-time P-256 key pair and a fresh random nonce for every sealing. The one-time private key is discarded.
- `keyVersion` is the organization key's version number (1, 2, …) as 4 bytes; a copy only opens for the version it was sealed for.
- Opening: the length must be exactly 126 and the first byte 1; the one-time public key must be a valid P-256 point; derive `shared` with the recipient's private key and the same `info`; open with the same `aad`. Any failure: refuse.
- The seal is **not** bound to the organization id (the id exists only after the first key is sealed) and has no sender authentication; the server decides who is a member.
- Vectors fix the one-time key and nonce so that the exact 126 bytes are checked, and add refusal cases.

### Key versions and rotation

Every organization file, folder and tag carries a `keyVersion`: its keys are wrapped by that version of the organization key, and the client opens the sealed copy of that same version. When a member is removed, a new version is made and sealed to the remaining members; items are re-wrapped from version N to N + 1 (their own keys do not change). A reader always uses the item's `keyVersion`, never "the newest". A folder's name hash (section 7.1) is made with the drive key of its `keyVersion`, so re-wrapping a folder key also needs the folder's new name hash, which the client makes after opening the sealed name.

## 12. Errors a client distinguishes

| Situation | Meaning for the person |
| --------- | ---------------------- |
| Settings outside section 4.3 | the server sent unsafe settings; sign-in stops |
| Account key does not open with the derived key | wrong password |
| Recovery text is not 52 valid characters with zero padding | not a recovery key |
| Recovery key text valid but the account key does not open | wrong recovery key |
| Chunk, metadata or wrapped key fails to open | damaged or foreign data |
| Sizes in section 6 do not add up | the file is refused as damaged |
| Share link key missing or not 43 valid characters | incomplete link |

Messages are for the application to word; the format only requires that nothing is returned in these cases.

## 13. Not part of this document

HTTP routes, sign-in tokens, upload and download protocols, limits and the key-parameters endpoint belong to the API description. Folder and tag *membership* (which file is in which folder) is plain server data and is not encrypted.

## 14. Test vectors (`vectors.json`)

One JSON file for all languages. Bytes are lowercase hex; texts are UTF-8; **passwords are given as the hex of their UTF-8 bytes**, because several vectors differ only in how an accent is composed and an editor could normalize the text by accident. `specVersion` is 1. Groups:

| Group | What it checks |
| ----- | -------------- |
| `chunks`, `chunkRefusals` | sealing and opening chunks; refusals: other index, file id, key, nonce prefix, a changed bit, truncation, extension |
| `wrappedKeys`, `wrappedKeyRefusals` | wrapping for every purpose; refusals: other purpose, identifier, key, wrong version byte, changed bits, truncation |
| `fileMetadata`, `folderMetadata`, `tagMetadata`, `metadataRefusals` | exact sealed bytes (with the JSON text), opening; refusals as above, including opening a file's metadata as a folder's |
| `folderNameHashes` | the name hash of section 7.1: index key, normalized bytes and hash for names that must give one hash (case, accent composition) or different ones |
| `keyDerivations` | Argon2id + HKDF with exact `authSecret` and `wrappingKey` (the wrapping key is shown through a wrapped probe key), for several parallelism values, a 64-byte salt and the real default settings |
| `passwordNormalization` | groups of passwords that look alike (composed and decomposed accents, full-width letters, the fi ligature, Angstrom, Korean jamo) that must give the same normalized bytes and the same `authSecret`; plus passwords that must give a different one |
| `rejectedPasswords` | empty text and invalid UTF-8 bytes that must be refused |
| `argon2Bounds` | settings on both sides of every limit of section 4.3, with `accepted` true or false |
| `recoveryKeys` | key bytes to text, texts read in forms people type, and texts that must be refused |
| `base64Url`, `shareKeys` | encodings, strict refusals, share link fragments |
| `accountKeys` | a full account for a fixed password and fixed randomness: wrapped by password, by recovery key, the wrapped private key, the recovery text |
| `apiTokens` | token text, the hash the server stores, the wrapping key from the unlock part and the wrapped account key (section 5.1) |
| `sealedOrganizationKeys`, `sealedOrganizationKeyRefusals` | exact 126 bytes with a fixed one-time key; opening; refusals |

Every implementation has a test that loads this file and must pass 100% of it, for **seal and open both directions** wherever the implementation has the primitive, and **every refusal** must fail without returning data.

Where it comes from: the Go package `backend/internal/ulnivo/blobprocessing/crypto` writes the file (`ULNIVO_UPDATE_VECTORS=1 go test` in that package) from code written independently of the browser code; the browser tests (`frontend/tests/encryption`) read it. After an intended format change, regenerate it and keep the old vectors by adding a new `specVersion` group instead of editing existing ones.

## 15. Known limits of this version

- Metadata JSON is not canonical: readers must parse it (section 7).
- The Go reference does not yet apply every reader rule of section 7 (for example, it accepts a negative size); it will when the Go engine is built.
- The sealed organization key has no sender authentication and is not bound to the organization id.
- NFKC depends on the Unicode version of the library (section 4.1).
