# Ulnivo wire format (encryption), version 1

Status: written from the audited code on 2026-12-10, together with [`vectors.json`](vectors.json). On 2026-12-26 the account signing key (section 8) and the signed member lists of organizations (sections 11.1 to 11.3) were added, before anyone used the service. Free service, no promises: the format may change, but a change adds a new version byte and new vectors and keeps the old ones, so existing data stays readable.

This document describes every byte that the browser and any other client (the desktop app, an SDK) must produce and accept so that the data the server stores can be opened. Everything here is standard cryptography; the parts that are ours are the byte layouts, the texts that are authenticated and two text encodings, which is why they are written down byte for byte. **You do not need to read the TypeScript to implement this.** If you do, the code and this document must agree; when they do not, the vectors decide and this document is wrong.

The server never sees a password, a key or a plaintext name of a file, folder or tag. It stores sealed bytes and checks only their shape. The names of organizations and who is in them are not secret from the server, but they are signed, so the server cannot change them (section 11.2).

## 0. Conformance

An implementation is **conformant** when it passes every group of [`vectors.json`](vectors.json) (section 14). Passing the vectors is the definition; reading this document is the way to get there.

A client that only works with **API tokens** (section 5.1), such as an SDK or a command line tool, needs a part of it: the groups `chunks`, `wrappedKeys`, `fileMetadata`, `folderMetadata`, `tagMetadata`, `metadataRefusals`, `folderNameHashes`, `apiTokens`, `base64Url` and `shareKeys`. It never sees a password, an account key, an organization key pair or a member list, because the token brings the drive keys with it.

Reading rules for the rest of the document:

- `‖` is concatenation. `u32be(n)` is `n` as 4 bytes big-endian, `u64be(n)` as 8 bytes big-endian.
- `len(x)` is the length of `x` in bytes. Texts are UTF-8 unless a section says otherwise.
- "Refuse" means: stop with an error and return no data. A reader never returns partly opened data.
- All key, nonce and salt bytes come from the operating system's cryptographically secure random generator, never from a seeded or time-based generator.

## 1. Primitives and constants

| Name | Value |
| ---- | ----- |
| Cipher | AES-256-GCM, 12-byte nonce, 16-byte tag, tag appended to the ciphertext |
| Key size | 32 bytes everywhere (file, folder, tag, drive, account, organization and recovery keys) |
| Password hash | Argon2id (RFC 9106), version 0x13 (19), output 64 bytes, no secret, no associated data |
| Key derivation | HKDF-SHA256 (RFC 5869), **empty salt** |
| Key agreement | ECDH on P-256; public key = uncompressed point, 65 bytes (`0x04 ‖ x ‖ y`); the shared secret is the 32-byte x coordinate |
| Signatures | ECDSA on P-256 with SHA-256; public key = uncompressed point, 65 bytes; signature = `r ‖ s`, 32 bytes each, big-endian (not DER) |
| Text encodings | base64url without padding (RFC 4648 section 5); Crockford base32 for recovery keys (section 9) and security codes (section 11.3) |

"Empty salt" in HKDF is RFC 5869's "not provided": the salt is a string of 32 zero bytes (the hash length). A library that distinguishes a missing salt from an empty one gives the same result in both cases; the vectors prove it.

## 2. What wraps what

```
password ──NFKC, Argon2id, HKDF──► authSecret (sent to the server, as base64url, in place of the password)
                              └──► wrappingKey ──wraps──► account key (32 random bytes)
recovery key (32 random bytes, shown as text once) ────wraps──► account key (second copy)
account key ──wraps──► private key (ECDH P-256 scalar)
account key ──wraps──► signing key (ECDSA P-256 scalar)
account key ──wraps──► personal drive key (one per key version) ──wraps──► file keys, folder keys and tag keys of the person's own drive
organization key (one per organization and key version) ──wraps──► the same three kinds in an organization drive
unlock part of an API token ──wraps──► the drive keys that token may use, and nothing else (section 5.1)
file key ──seals──► every chunk of the file, and the file's metadata
folder key ──seals──► the folder's name;   tag key ──seals──► the tag's name and color
organization key ──sealed to each member's public key──► sealed organization key (section 11)
signing key of an owner or admin ──signs──► member list: who is in, with which public keys, and which organization keys are real (section 11.2)
```

The key that wraps the file, folder and tag keys of a drive is called the **drive key**, of the version in the item's `keyVersion`: a personal drive key for a person's own drive, an organization key for an organization drive. The account key never wraps an item itself, so handing out a drive key hands out one drive and not the account.

## 3. Randomness and identifiers

- File key, folder key, tag key, account key, personal drive key, organization key, recovery key: 32 random bytes each.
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
| `signing-key` | the account key | `base64url(account signing public key)` |
| `drive-key` | the account key | `<version>/<how many versions there are>` in decimal, for example `2/3` |
| `file-key` | the drive key | the file id |
| `folder-key` | the drive key | the folder id |
| `tag-key` | the drive key | the tag id |
| `drive-key/api-token` | `HKDF-SHA256(unlockPart, empty salt, info "ulnivo/api-token-unlock/v1", 32 bytes)` (section 5.1) | `<drive id, lowercase>/<version>` |
| `api-token-unlock` | the account key | the API token id, lowercase |
| `organization-key` | reserved: valid in this format, but current clients use this text only inside the sealed organization key (section 11) | |

Note that the plaintext of `private-key` and `signing-key` is a 32-byte P-256 private scalar (big-endian).

```
open(wrappingKey, wrapped, purpose, identifier):
    if len(wrapped) < 29 or wrapped[0] != 0x02: refuse          # 29 = 1 + 12 + 16
    nonce = wrapped[1..13];  ciphertext = wrapped[13..]
    return AES-GCM-open(wrappingKey, nonce, ciphertext, aad(purpose, identifier))   # refuse on tag failure
```

A key wrapped with the **master key format** (first byte `0x01`, used by the server for its own secrets) is never valid here. Refuse every first byte other than 2. A wrapped key that opens to something other than 32 bytes is not a key: refuse.

### 5.1 API tokens

A token text is `ulnivo_pat_<authPart>.<unlockPart>`; each part is 32 random bytes as base64url without padding (43 characters). The server is sent `Authorization: Bearer ulnivo_pat_<authPart>` only (never the dot or the unlock part) and stores `SHA-256(UTF-8 of "ulnivo_pat_" + authPart text)`. 
A token works in the drives its owner chose, and carries the keys of those drives. The owner's client wraps each version it holds of each drive key with the wrapping key derived from the unlock part (purpose `drive-key/api-token`). It also wraps the 32 bytes of the unlock part with the account key (purpose `api-token-unlock`; the client chooses the token id, a version 4 UUID), so that it can give the token more keys later without asking the owner for the token.

- A program reads `GET /api-token/key-material`: the drives with their wrapped keys. It uses the key of an item's `keyVersion` to open it, and the **highest** version it has for everything it writes.
- When the key of an organization changed, writing with the old version answers 409 `key_version_changed`. The next client of the owner that unlocks wraps the new version for the token. The program then reads the key material again.
- The program needs no organization key pair and no member list: the owner's client took each key from a checked list (section 11.2) before it wrapped it, and the server cannot make a key that opens with the unlock part.
- A token holds what it was given: nobody can take a drive key back from a program that already read it. Revoking a token ends its access to the server; a new drive key ends what it could open of new files.
- `upload` without `read` is a rule of the server. The keys a program needs for uploading would also open the files.

The `apiTokens` vectors fix every value.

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

- `driveKey` is the drive key of section 2 **of the folder's `keyVersion`**. The hash key therefore changes when a drive gets a new key version, and the client sends a new hash for every folder together with its re-wrapped key (section 11, rotation).
- `lowercase` is the Unicode default full lowercase mapping, independent of language and locale (JavaScript `String.prototype.toLowerCase()`, Go `cases.Lower(language.Und)`), including the final sigma rule (`ΟΔΟΣ` becomes `οδος`) and `İ` becoming `i` plus U+0307. Case folding beyond that is **not** applied, so `ß` and `ẞ` differ in what they become (`ß` stays, `ẞ` becomes `ß`), and `STRASSE` and `Straße` are different names.
- The name is **not trimmed**: `releases` and ` releases ` are different names. Clients should trim what a person types before sealing it, as the web client does.
- The sealed name keeps the text as the person typed it (section 7): normalization only feeds the hash.
- An empty name or a name that is not valid UTF-8 is refused before hashing.
- **Finding a folder by name:** `GET /drives/{driveOwnerId}/folders?parentId=<folder id or root>&nameHash=<hash>` returns the folders with that hash (zero or one), so a client does not need the whole list.
- What the server learns: it cannot reverse a hash, but it sees which folders of a drive have equal names (in different folders too, because the folder is not part of the message), and it can test a guess only with the key, which it does not have.

The `folderNameHashes` vectors give the drive key, the name (hex of its UTF-8 bytes, so an editor cannot change how an accent is composed), the index key, the normalized bytes and the hash, for composed and decomposed accents, capitals, the final sigma, `İ`, `ẞ`, Korean text, names with spaces and a long name.

### 7.2 Sealed thumbnail

A small picture of an image file, made by the client so the server never sees a picture. It is sealed like the file's metadata (section 7), with the file key, but the plaintext is the picture's bytes and not JSON:

```
sealed = 0x03 ‖ nonce(12) ‖ AES-256-GCM(fileKey, nonce, picture bytes, aad) ‖ tag(16)
aad    = 0x03 ‖ u32be(len "file-thumbnail") ‖ "file-thumbnail" ‖ u32be(len fileId) ‖ fileId
```

- The purpose is `file-thumbnail` and the identifier is the file id. A thumbnail therefore never opens as the file's metadata, a chunk or a wrapped key, and never on another file.
- **A fresh random 12-byte nonce for every seal.** A thumbnail made again for the same file (the first one was lost, or the picture changed) gets a new nonce; never seal two pictures with one nonce.
- The picture is WebP with its longest side at most 256 pixels, about 8 to 15 KiB. Readers must not trust the bytes: decode them with an image decoder and show the file's normal icon when that fails.
- Stored with `PUT /drives/{driveOwnerId}/files/{fileId}/thumbnail` and read with `GET` on the same path (signed-in users only; API tokens are refused). The server checks only that the body is at most `ULNIVO_THUMBNAIL_MAX_BYTES` (32 KiB by default, sealed bytes), at least 29 bytes, and starts with the byte 3. A sealed thumbnail is 29 bytes larger than its picture.
- A thumbnail is only a cache. It is not part of the file's checks of section 6, it does not count towards the stored bytes of the drive, and it is deleted with the file. A file without one answers 404 `no_thumbnail`; the client then makes one when it has the file's content and sends it with PUT. Rotating an organization key does not change file keys, so thumbnails stay valid.
- What the server learns: that a file has a thumbnail (so it is probably a picture) and the thumbnail's size.

The `fileThumbnails` vectors fix the nonce, the picture bytes and the sealed bytes; the refusals of the metadata group include a thumbnail opened as metadata and the other way round.

## 8. Account key material

Created once at registration, in the client:

```
accountKey   = random(32)
recoveryKey  = random(32)
driveKey     = random(32)                                       # version 1 of the key of the person's own drive
(privateScalar, publicKey) = new ECDH P-256 key pair            # publicKey: 65 bytes
(signingScalar, signingPublicKey) = new ECDSA P-256 key pair    # signingPublicKey: 65 bytes, never the same pair as above
identifier   = base64url(publicKey)
wrappedAccountKeyByPassword = wrap(wrappingKey,  accountKey,   "account-key/password", identifier)
wrappedAccountKeyByRecovery = wrap(recoveryKey,  accountKey,   "account-key/recovery", identifier)
wrappedPrivateKey           = wrap(accountKey,   privateScalar, "private-key",         identifier)
wrappedSigningKey           = wrap(accountKey,   signingScalar, "signing-key",         base64url(signingPublicKey))
wrappedDriveKeys[1]         = wrap(accountKey,   driveKey,      "drive-key",           "1/1")
```

(`wrap` is section 5, with the recovery key bytes used **directly** as an AES-256 key: it is full-entropy random, so no derivation is applied.) The server stores `salt`, the Argon2 settings, the wrapped values, the two public keys and the SHA-256 of the recovery proof (section 9.1). Sign-in: derive from the password (section 4), fetch the wrapped values, open `wrappedAccountKeyByPassword`, then `wrappedPrivateKey`, `wrappedSigningKey` and every drive key. A reader checks that each opened scalar belongs to the public key next to it. It opens drive key number N of a list of T with the identifier `N/T`: a server that leaves out the newest version, or changes the order, makes every key fail. A wrong password makes the first open fail: that is how a wrong password is detected. Changing the password only re-wraps the account key under a new wrapping key and a new salt; the account key, the drive keys, the recovery copy and both key pairs stay.

### 8.1 Replacing every key

A new password does not help against someone who already has the account key. For that the client makes a complete new set: account key, both key pairs, recovery key, password wrap, and **one more version of the drive key**. In the same request it sends, wrapped by the new account key:

- every earlier version of the drive key, so that the files stay readable. All versions are wrapped again, because the number of versions is part of the identifier;
- every earlier key pair, the one just replaced included, as **retired key pairs** (`private-key` and `signing-key` with the public keys of that pair as identifiers).

The server refuses a set that loses a drive key or a key pair, and ends every sign-in and every API token. Afterwards the client

1. wraps the file, folder and tag keys of the person's own drive again, from the older versions to the newest one (the same queue as after a change of an organization key, section 11);
2. puts the new public keys into the member lists of the organizations the person manages, with a new organization key, signed with the signing key the list still names (section 11.2, rule 5). In the others an owner or admin does that; until then the retired key pair opens the organization key.

What this cannot do: somebody who had the old account key may have read the drive keys and file keys of that time. Files that existed before the replacement are safe only from people who could not fetch them.

The `accountKeys` vectors give a complete set for a fixed password and fixed randomness, including one password typed with decomposed accents.

## 9. Recovery key text

The 32 recovery key bytes are shown as text, once, for the person to keep.

- Alphabet (Crockford base32, no I, L, O or U): `0123456789ABCDEFGHJKMNPQRSTVWXYZ`. **Not RFC 4648 base32.**
- Writing: take the 256 bits most significant first, append 4 zero bits (260 bits), cut into 52 groups of 5 bits, map each to a character, and insert `-` after every 4 characters: `ABCD-EFGH-…` (13 groups, 52 characters).
- Reading: uppercase ASCII letters, drop `-` and whitespace, read `O` as `0`, `I` and `L` as `1`. The result must be exactly 52 characters, each in the alphabet. Convert to 260 bits; the **last 4 bits must be zero** (so one key has exactly one text); the first 256 bits are the key. Anything else: refuse as "not a recovery key". There is no check symbol. A text that is a valid recovery key but does not open the account's `wrappedAccountKeyByRecovery` is "the wrong recovery key" (a separate case for the person).
- Input whitespace: implementations must ignore at least ASCII space, tab, carriage return and line feed; the vectors use only these.

### 9.1 Recovery proof

```
recoveryProof = HKDF-SHA256(ikm = recoveryKey, salt = empty, info = "ulnivo/recovery-proof/v1", length = 32)
```

Sent to the server as base64url whenever a recovery key is set (with the key material, or when the recovery key is replaced) and again when the recovery key is used to set a new password. The server stores only its SHA-256 and refuses a new password without the matching proof. It opens nothing and the recovery key cannot be computed from it. Without it, a stolen session could set a password of its own; that password would open nothing, but the server would accept it as "the current password" for replacing the recovery key, and the account key would be lost.

## 10. base64url and share link keys

- **base64url**: RFC 4648 section 5 alphabet (`A–Z a–z 0–9 - _`), **no padding**. Writing is the standard algorithm. **Reading is strict**: any character outside the alphabet (including `=`, `+`, `/`, spaces and line breaks) refuses; a length of 1 modulo 4 refuses; leftover bits at the end must be zero, so one value has exactly one text. (Many libraries are lenient here; check yours against the `base64Url` vectors.)
- **Share link key**: the file key as base64url, 43 characters, placed after the `#` of the link (the fragment is never sent to the server). Reading: drop **one** leading `#` if present; the rest must be exactly 43 characters and decode, strictly, to 32 bytes. Anything else: "the link is incomplete or damaged". A client that opens a share also needs the file's `noncePrefix`, `fileId`, sealed metadata and chunk size, which the server returns; the metadata identifier is the file id.
- **Share links**: the website makes `https://<site>/s?token=<token>#<key>`. It hands the same share to a desktop app as `ulnivo://share/<token>/<key>`; this link names no server, so nobody can point the app at another one: the app uses the server it was built for, and it asks the person before it downloads anything. A client that is given a website link compares its site with its own server and refuses another one.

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
- The seal has no sender authentication and is not bound to an organization: anyone can seal something to a public key. A reader therefore **must** check an opened key against the member list (section 11.1) before using it.
- Vectors fix the one-time key and nonce so that the exact 126 bytes are checked, and add refusal cases.

### Key versions and rotation

Every organization file, folder and tag carries a `keyVersion`: its keys are wrapped by that version of the organization key, and the client opens the sealed copy of that same version. When a member is removed, a new version is made, named in the next member list and sealed to the remaining members; items are re-wrapped from version N to N + 1 (their own keys do not change). A reader always uses the item's `keyVersion`, never "the newest". A folder's name hash (section 7.1) is made with the drive key of its `keyVersion`, so re-wrapping a folder key also needs the folder's new name hash, which the client makes after opening the sealed name.

Someone who leaves does not make a new version: they would know it. The next member list, signed by an owner or admin who stays, drops them and brings the new version.

### 11.1 Key commitment

Names an organization key without telling anything about it, so that a signed member list can say which keys are real.

```
commitment = HKDF-SHA256(ikm = organizationKey, salt = empty, info = "ulnivo/organization-key-commitment/v1", length = 32)
```

A reader that opened the sealed copy of version `N` computes the commitment and compares it with entry `N` of the list. If they differ, the server handed out a key that the members did not sign: refuse, and use nothing from it.

### 11.2 Signed member list (format version 1)

Who is in an organization, with which role and which public keys, and which organization keys exist. Every change makes a new list, signed by the owner or admin who made it; the lists form a chain. The server stores the chain and enforces the same rules, but a client does not have to trust it: it checks the chain itself.

```
manifest = 0x01 ‖ u32be(sequence) ‖ previous(32) ‖ signerUserId(16)
         ‖ u32be(len name) ‖ name
         ‖ u32be(k) ‖ k × commitment(32)                    # entry N is organization key version N, k is the current version
         ‖ u32be(m) ‖ m × member
member   = userId(16) ‖ role(1) ‖ publicKey(65) ‖ signingPublicKey(65)
role     = 1 owner, 2 admin, 3 member, 4 viewer

signature      = ECDSA-P256-SHA256(signing key of the signer, "ulnivo/organization-manifest/v1" ‖ manifest)      = 64 bytes r ‖ s
previous       = SHA-256(manifest bytes of the list before);  in the first list: random(32)
organizationId = the first 16 bytes of SHA-256(first manifest), as a UUID of version 8:
                 byte 6 = (byte 6 & 0x0f) | 0x80,  byte 8 = (byte 8 & 0x3f) | 0x80,  written in lowercase
```

User ids are the 16 bytes of the UUID. Members are sorted by those bytes, strictly ascending, so there is exactly one encoding of a list. The signature covers the bytes: a reader verifies the bytes it received and never encodes them again.

**A list on its own** is refused unless: the format byte is 1; every length fits and no byte is left over; `1 ≤ m ≤ 1000` and `1 ≤ k ≤ 10000`; the name is 1 to 100 characters (Unicode code points) of valid UTF-8 without control characters and without white space at either end; every role is known; every public key is a point on P-256; the members are in order and nobody appears twice.

**The first list**: `sequence` 1, one commitment, one member who is an owner and the signer; the signature verifies with the signing key in the list; its hash gives the id of the organization.

**Every next list**, compared with the one before it:

1. `sequence` is one more and `previous` is the hash of the list before.
2. The signer is an owner or admin **in the list before**, and the signature verifies with the signing key named **there**.
3. Only an owner changes who the owners are (adding, removing, promoting or demoting one) or which public keys an owner has. At least one owner stays.
4. The signer is still in the new list, in whatever role. (Someone who leaves asks the server; see below.)
5. The name does not change.
6. The commitments of the list before stay as they are, with at most one new one after them. When somebody is missing from the new list, or somebody who stays has another public key than before, there must be a new one: a person has other keys only after replacing them (section 8.1), so somebody else may hold the old ones.

A client that opens an organization:

- asks for the lists from the one it checked last (the first one on a new device), checks each against the one before, and remembers the sequence number and hash of the newest one. The server sends at most 100 lists in one answer; fewer than 100 means that they were the last ones.
- refuses the organization when the list it remembers does not come back with the same hash (an older or another history), when the first list does not give the id it asked for, or when the newest list does not name the person with exactly their own two public keys, those of today or those of one of their retired key pairs.
- shows the owner or admin the security code (section 11.3) of somebody whose public keys are about to change, as when adding the person. A client changes only the person's **own** keys without asking.
- takes roles and public keys only from the checked list, and organization keys only when they match their commitment.

Leaving is a request to the server, not a list: someone who left is still named in the newest list until an owner or admin signs the next one. That one must drop them, with a new organization key. When the person who left was an owner, rule 3 means that another owner has to sign it.

### 11.3 Security codes

What two people read to each other to be sure the server did not swap a public key or invent an organization.

```
code = the first 15 bytes of SHA-256(prefix ‖ parts) in Crockford base32 (24 characters), in groups of 4 with "-" between them
person:        prefix = "ulnivo/person-code/v1",        parts = publicKey(65) ‖ signingPublicKey(65)
organization:  prefix = "ulnivo/organization-code/v1",  parts = the organization id as text
```

An admin compares the code of a person before adding them: the list they sign names these keys for good. A member compares the code of the organization once on each new device: the id is the hash of the first list, so the same code means the same organization, and every later change in it is signed.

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
| A member list breaks a rule of section 11.2, or an organization key does not match its commitment | the organization did not pass the safety check; nothing from it is used |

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
| `fileThumbnails` | sealing and opening a thumbnail (section 7.2): exact sealed bytes for pictures of 1, 300 and 12000 bytes; its refusals are in `metadataRefusals` |
| `folderNameHashes` | the name hash of section 7.1: index key, normalized bytes and hash for names that must give one hash (case, accent composition) or different ones |
| `keyDerivations` | Argon2id + HKDF with exact `authSecret` and `wrappingKey` (the wrapping key is shown through a wrapped probe key), for several parallelism values, a 64-byte salt and the real default settings |
| `passwordNormalization` | groups of passwords that look alike (composed and decomposed accents, full-width letters, the fi ligature, Angstrom, Korean jamo) that must give the same normalized bytes and the same `authSecret`; plus passwords that must give a different one |
| `rejectedPasswords` | empty text and invalid UTF-8 bytes that must be refused |
| `argon2Bounds` | settings on both sides of every limit of section 4.3, with `accepted` true or false |
| `recoveryKeys` | key bytes to text, texts read in forms people type, and texts that must be refused |
| `base64Url`, `shareKeys` | encodings, strict refusals, share link fragments |
| `accountKeys` | a full account for a fixed password and fixed randomness: wrapped by password, by recovery key, the wrapped private key and signing key, the versions of the drive key, the recovery text, the recovery proof |
| `apiTokens` | token text, the hash the server stores, the wrapping key from the unlock part, the drive keys wrapped by it and the unlock part wrapped by the account key (section 5.1) |
| `sealedOrganizationKeys`, `sealedOrganizationKeyRefusals` | exact 126 bytes with a fixed one-time key; opening; refusals |
| `organizationKeyCommitments` | the commitment of section 11.1 |
| `organizationManifests` | a history of member lists with exact bytes, hash and signature, the organization id it gives, and lists that must be refused: `after` says after how many lists of the history each one comes (0: as a first list) |
| `securityCodes` | the codes of section 11.3 for people and organizations |

Every implementation has a test that loads this file and must pass 100% of it, for **seal and open both directions** wherever the implementation has the primitive, and **every refusal** must fail without returning data.

Where it comes from: the Go package `backend/internal/ulnivo/blobprocessing/crypto` writes the file (`ULNIVO_UPDATE_VECTORS=1 go test` in that package) from code written independently of the browser code; the browser tests (`frontend/tests/encryption`) read it. After an intended format change, regenerate it and keep the old vectors by adding a new `specVersion` group instead of editing existing ones.

## 15. Known limits of this version

- Metadata JSON is not canonical: readers must parse it (section 7).
- The Go reference does not yet apply every reader rule of section 7 (for example, it accepts a negative size); it will when the Go engine is built.
- The sealed organization key has no sender authentication; the commitment in the member list takes its place (section 11.1).
- The member list protects against the server, not against the people who manage the organization: an owner or admin can add anyone, with any keys. A removed or departed admin, together with the server, can still sign a list that continues from the one before their removal, and show it to someone who has not seen the newer one yet.
- After somebody replaced their keys, the list names the old ones until an owner or admin confirms the new ones. Until then someone with the old keys, together with the server, could still open that organization's key, and in the name of an owner or admin sign a list.
- The server can hold back new lists. A client then works with an older state, but never with one older than it already checked.
- On a new device the first list is taken on the word of the server until the person compares the organization's code.
- The email addresses shown next to members come from the server and are not signed.
- Signing may use randomness, so an implementation only has to verify the signatures of the vectors, not to make the same bytes.
- NFKC depends on the Unicode version of the library (section 4.1).
