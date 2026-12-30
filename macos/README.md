# fb for macOS

The native app targets Apple Silicon and macOS 26 or later. SwiftUI hosts the
existing web interface in WebKit. The Go rendering engine is linked into the
app as a C archive; the app does not launch an HTTP server or use localhost.
Pandoc 3.12.1 is bundled as a private converter executable. End users need
neither Homebrew nor a separate Pandoc installation.

**Browsing is read-only:** opening files, navigating folders, and running SQL
queries do not edit, move, rename, or delete your originals. Dropping a file or
folder into the app changes what you are viewing and opens the original in
place.

Existing server users should first follow the
[stop/uninstall migration steps](../README.md#migrating-from-the-server).
For a fresh installation, download the
[signed and notarized release](https://github.com/xoba/fb/releases/latest)
directly, or run `brew install --cask xoba/tap/fb`.

## Build locally

The developer machine needs Xcode, XcodeGen 2.44 or later, Python 3, and the Go
version specified by the repository's `go.mod`. From the repository root:

```sh
macos/Scripts/build.sh
open macos/.build/xcode/Build/Products/Debug/fb.app
```

The script downloads the pinned official Pandoc ZIP into the ignored `.build`
directory and verifies its SHA-256, signature, architecture, version, and library
dependencies. It builds the Go archive, generates `FB.xcodeproj`, and builds the
Swift app. `project.yml` is the source of truth; do not commit the generated
project. The initial download requires a network connection; ordinary use of
local content does not.

The build also verifies the bundled fb, Go dependency, and MathJax license
notices. After changing Go modules, the Go toolchain, or embedded MathJax,
regenerate and review them with `python3 macos/Scripts/prepare-go-notices.py`.

Local builds select the first available Apple Development identity, falling
back to an ad-hoc signature. Override with `FB_SIGN_IDENTITY='…'`, or use
`FB_SIGN_IDENTITY=-` for an explicit ad-hoc build. These signatures are for local
development and do not establish a notarized public download. The app enables
the hardened runtime and is not sandboxed in this direct-download version.

```sh
CONFIGURATION=Release macos/Scripts/build.sh
```

Additional arguments are forwarded to `xcodebuild`. The generated project can
be opened in Xcode after the first script build; the Go archive must be rebuilt
with the script when Go sources change.

## Redeploy locally

"Redeploy" means build the latest source and install the resulting app to
`~/Applications/fb.app`:

```sh
macos/Scripts/deploy.sh
```

This runs an incremental Release build, stages and verifies the complete bundle,
then replaces the installed copy with rollback on failure. Only a running app
at that installed path is asked to quit; it reopens after installation. Running
Debug copies are left alone. The source revision appears in About File Browser; builds
from an uncommitted working tree carry a `-dirty` suffix. Commit before deploying
when the installed app should identify a clean revision. The build script also
accepts an explicit `FB_BUILD_REVISION` override.

Local redeployment uses the available development signature. It does not perform
Developer ID distribution signing or notarization, contact those services, or
publish the app.

To install an already notarized release built from the current clean checkout,
preserving its distribution signature and ticket:

```sh
macos/Scripts/deploy.sh --notarized-app /absolute/path/to/notarized/fb.app
```

This verifies the recorded Git revision, Developer ID signatures, stapled ticket,
and Gatekeeper acceptance before installing it to the same location.

An existing Dock shortcut from an older development build can retain a stale
bookmark and show a placeholder after fb quits. Remove that shortcut from the
Dock, open `~/Applications/fb.app`, and choose Options → Keep in Dock on its
new icon. Removing the shortcut does not remove the app or documents.

## Opening files and folders

From a terminal, use the `fb` command the cask installs:

```sh
fb README.md
fb 'desktop_remote.go#L55'
fb 'desktop_remote.go#L55-L65'
fb .
fb https://docs.agentmail.to/agent-onboarding.md
```

The command is a shell script at `fb.app/Contents/Resources/bin/fb`. It resolves
symlinks to find the app that contains it and opens paths and URLs there with
`open -a`, so each installed copy opens its own files. `fb --version` reads that
app's `Info.plist` and prints its version, build number, and source revision. See
[Open from the terminal](../README.md#open-from-the-terminal) for linking it
after a direct download.

For local [line links](../docs/linking.md#links-to-lines), the command sends an
absolute path and anchor to that specific app using a private, unregistered
URL scheme. This preserves the anchor when the app is already running and
when launching it. Existing filenames containing `#` take precedence.

Use File → Open (⌘O), Finder's Open With, or drop files and folders directly
onto the document view. Dropping items is navigation: the first opens in the
current window, and additional items open in separate windows. The app uses
the original filesystem URLs without uploading, importing, moving, or editing
the items. Browsing and SQL queries remain read-only. Rendering and conversion
may create temporary files, and the app saves preferences such as zoom and the
last opened location.

The toolbar and menus provide Back/Forward, Reload, Reveal in Finder, Find
(⌘F), Print (⌘P), zoom, and Save a Copy (⇧⌘S). Find temporarily replaces the
path in the same toolbar row. Escape or Done restores the path.
[Online Markdown](../docs/linking.md#online-markdown) opens in fb, and ordinary
web pages open in the default browser. Hover over a link to preview its destination
at the bottom of the window, including any query or heading anchor. Local destinations appear
as paths relative to the current page when shorter than the absolute path.
Links within the same page show just the `#anchor`.
Save a Copy writes only to a destination explicitly selected in the save panel
and can replace an existing file there.
The most recent filesystem location is remembered across launches.
Symbolic links to files and folders work in directory listings and Markdown
links, including links with absolute targets. Navigation keeps the symlink's
path, so relative links and resources continue to resolve through it.

The Help menu opens fb's documentation in an fb window. See
[Documentation](#documentation).

File → Print prints the active window's rendered page, including Markdown
formatting, tables, images, and math. Long documents flow across printed pages.
Use the standard print dialog to select a printer, paper size, or page range,
or choose **Save as PDF** from its PDF menu.

View → Zoom In and Zoom Out adjust document zoom between 50% and 300%.
Your last chosen level is saved for new windows and future launches; existing
windows keep their current zoom. Actual Size (⌘0) resets the current window and
the saved default to 100%.

This direct-download build uses the current user's filesystem permissions and
normal macOS privacy prompts. It is not a sandboxed Mac App Store build. Git
annotations are optional and omitted when Git/developer tools are unavailable;
ordinary document viewing does not require them.

## Documentation

The Help menu's pages are the Markdown files in [`docs/`](../docs/index.md), and fb
displays them as it does any other Markdown. `Scripts/embed-docs.sh` copies them
into `Contents/Resources/docs` at build time, with the tracked sample files beside
them in `Contents/Resources/examples`. Those keep their relative positions, so a
link such as `../../examples/formats/library.csv` works in the app, in a checkout,
and on GitHub.

This is deliberately not an Apple Help Book. A Help Book is HTML opened in a
separate viewer, which could not follow a link to a line of a source file or open
a sample. The app still uses the standard surfaces: `FBHelp.swift` builds a small
search index from the bundled Markdown on first use, and registers it through
`NSUserInterfaceItemSearching` so that results appear in the Help menu's search
field. Bundled pages stay out of Open Recent and the location restored at launch.

`go test` holds the pages to the code: every registered extension must be
documented, every file type page must follow the common outline, and every link,
heading anchor, and line anchor must resolve to something that ships. To document a
new format, add it to its table in `docs/file-types/index.md`, give it a page or a
place on one, and add it to `documentedTypes` in `docs_test.go`.

## Verification

```sh
go test ./...
go test -race -tags fbmac ./...
go vet -tags fbmac ./...
macos/Scripts/smoke-test.sh
```

The last command needs a logged-in graphical Mac session and Python 3. It
creates disposable fixtures under `.build/smoke`, compiles the actual Swift/Go
bridge, and exercises WebKit loading, Pandoc, math, assembly highlighting, relative resources, native
file/folder pasteboard URLs, SQL form submission and script requests, archive
members, email MIME navigation and decoded attachments, embedded email images,
inbox listings, HTML script sandboxing, audio metadata, PDF navigation, formatted
printing to PDF, native link destination previews, line anchors in each of their
forms, and every Help page with its search anchors. A temporary window is
required because WebKit defers media loading for unattached views.

Run `FB_TEST_AGENTMAIL=1 macos/Scripts/smoke-test.sh` to include a live check
that opens the AgentMail onboarding guide, follows a link to a heading in
another document, goes Back, and opens a Markdown link on another host.

## Signing and packaging

The public channels are a notarized GitHub Release download and
`brew install --cask xoba/tap/fb`. Version 0.1.17 (build 19) updates the Go
libraries behind Parquet, SQLite, image, and HTML support. The release tag is
[`mac-v0.1.17`](https://github.com/xoba/fb/releases/tag/mac-v0.1.17). Public packages
require Developer ID signing and notarization before publication. See
[Distribution.md](Distribution.md) for the concrete release workflow and
legacy-server migration. Local redeployment is separate from publication.

### Preferred: local signing and API-key notarization

Set up a **Developer ID Application** certificate and its matching private key
in the Mac's signing keychain once. Import an existing identity from a protected
backup, or create a local private key and certificate request, obtain the
Developer ID Application certificate from Apple, and install it in the same
keychain. A certificate alone is insufficient without its matching private key.

For a new identity, the one-time setup is:

1. Create a certificate signing request (CSR) on the signing Mac, keeping its
   private key in the login keychain.
2. Sign into Apple's [Certificates, Identifiers & Profiles](https://developer.apple.com/account/resources/certificates/list)
   as the team's Account Holder. Add a **Developer ID Application** certificate,
   upload the CSR, and download the issued `.cer` file. Apple documents these
   steps in [Developer ID certificates](https://developer.apple.com/help/account/certificates/create-developer-id-certificates/).
3. Import the downloaded certificate into the same keychain as the private key:

   ```sh
   security import /absolute/path/to/developerID_application.cer \
     -k "$HOME/Library/Keychains/login.keychain-db"
   security find-identity -v -p codesigning
   ```

Use the exact `Developer ID Application: ...` identity reported by the last
command. The API key used below authenticates notarization; it does not replace
the signing identity or issue the Developer ID certificate.

Subsequent releases use that local identity and an existing team API key for
notarization; they do not require a recurring Xcode account session. The packaging
script does not create certificates or change the Apple developer account.
From the intended clean, committed checkout, sign without submitting:

```sh
test -z "$(git status --porcelain)" &&
env -u NOTARY_PROFILE \
  DEVELOPER_ID_IDENTITY='Developer ID Application: Your Name (YOURTEAMID)' \
  macos/Scripts/package.sh
```

This builds Release, signs Pandoc before signing the containing app, verifies
the signatures, and writes the signed app, ZIP, and checksum under
`.build/distribution/fb-0.1.17-arm64`. Packaging refuses an existing staged app;
preserve earlier output before preparing another package for the same version.
The ZIP is explicitly named `signed` until notarization succeeds.

Then submit with an existing team API key whose file permissions are `600`.
Replace the placeholders with the key's settings and signing team. Use a fresh
output directory distinct from the signed package directory:

```sh
env -u NOTARY_PROFILE \
  ASC_RELEASE_KEY_PATH=/absolute/path/to/AuthKey_KEYID.p8 \
  ASC_RELEASE_KEY_ID=YOURKEYID \
  ASC_RELEASE_ISSUER_ID=YOUR-ISSUER-UUID \
  FB_DEVELOPMENT_TEAM=YOURTEAMID \
  macos/Scripts/notarize-existing.sh \
  macos/.build/distribution/fb-0.1.17-arm64/fb.app \
  macos/.build/distribution/fb-0.1.17-arm64-notarized
```

The notarization script preserves the signed input, submits a staged copy,
waits for acceptance, staples and validates the ticket, checks Gatekeeper, and
creates the final `notarized` ZIP and checksum. Neither command publishes a
release. Existing Keychain notarization profiles remain an alternative below.

### Cloud Developer ID signing

Cloud signing is an optional fallback when a local Developer ID private key is
unavailable. Xcode's archive/export workflow can use Apple's cloud-managed
Developer ID certificate. This is separate from the preferred local workflow
above. Sign into Xcode > Settings > Accounts with the Account Holder, or an
account granted cloud Developer ID
access. The script can also authenticate with an existing team API key that has
the required cloud Developer ID permission; successful iOS signing alone does
not prove that permission.

Commit the intended release source and run a local build to prepare the matching
Go archive, Pandoc, and generated project. From the repository root, create a
development-signed archive. The clean-checkout guard prevents archiving
uncommitted source, and the explicit revision keeps About File Browser tied to the commit:

```sh
test -z "$(git status --porcelain)" &&
xcodebuild archive -project macos/FB.xcodeproj -scheme FB \
  -configuration Release -destination 'generic/platform=macOS' \
  -derivedDataPath macos/.build/xcode -archivePath macos/.build/FB.xcarchive \
  CODE_SIGN_STYLE=Manual CODE_SIGN_IDENTITY='Apple Development' \
  DEVELOPMENT_TEAM=YOURTEAMID \
  FB_BUILD_REVISION="$(git rev-parse --short HEAD)"
```

Then export using the account already signed into Xcode:

```sh
FB_DEVELOPMENT_TEAM=YOURTEAMID \
  macos/Scripts/export-cloud.sh --xcode-account macos/.build/FB.xcarchive
```

This mode does not require, read, or pass API key settings. As an alternative,
use an existing team API key that is authorized for cloud Developer ID signing:

```sh
ASC_RELEASE_KEY_PATH=/absolute/path/to/AuthKey_KEYID.p8 \
ASC_RELEASE_KEY_ID=YOURKEYID ASC_RELEASE_ISSUER_ID=YOUR-ISSUER-UUID \
FB_DEVELOPMENT_TEAM=YOURTEAMID \
  macos/Scripts/export-cloud.sh --api-key macos/.build/FB.xcarchive
```

Key ID, issuer, and team can be overridden; see `--help`. This invokes
`xcodebuild -exportArchive` with `method=developer-id`, `destination=export`, and
automatic distribution signing. Running it contacts Apple and can create
managed certificates/profiles. It does not publish the app or upload it to App
Store Connect. Xcode 27 permits automatic export from a manually signed archive;
the installed `xcodebuild -help` documents these options.

The script verifies the app **and the bundled Pandoc executable** have the
expected team's Developer ID signatures, hardened runtime, and secure
timestamps. It produces a signed ZIP, with notarization still a separate step.
An Apple permission error is preserved in the export log without retries that
change the account or credentials. See Apple's [cloud-managed certificates
guide](https://developer.apple.com/help/account/certificates/cloud-managed-certificates/)
and [macOS distribution-signing
workflow](https://developer.apple.com/documentation/xcode/creating-distribution-signed-code-for-the-mac/).

### Notarize an existing signed export

Use `notarize-existing.sh` on any existing locally or cloud-signed Developer ID
app or ZIP. No local Developer ID private key is needed for this step. Check the signatures and
architecture without submitting anything:

```sh
FB_DEVELOPMENT_TEAM=YOURTEAMID \
  macos/Scripts/notarize-existing.sh --check-only /absolute/path/to/export/fb.app
```

Submit using an existing Keychain profile:

```sh
env -u ASC_RELEASE_KEY_PATH NOTARY_PROFILE='your-existing-profile' \
  FB_DEVELOPMENT_TEAM=YOURTEAMID \
  macos/Scripts/notarize-existing.sh /absolute/path/to/export/fb.app \
  macos/.build/distribution/fb-0.1.17-arm64-notarized
```

For API-key authentication, use the preferred command above with the desired
input path. Choose one authentication method and a fresh output directory. Key ID,
issuer, team, and timeout overrides are described by `--help`. The script
preserves the input, submits a staged copy to Apple, and keeps the submission
result and available developer log. Only after acceptance, stapling, ticket
validation, and Gatekeeper checks does it create
`fb-<version>-arm64-notarized.zip` and its SHA-256 file in the output directory.
It does not build, sign, install, tag, or publish the app.

Prepare the Pandoc source distribution before publishing:

```sh
python3 macos/Scripts/prepare-pandoc-source.py
```

This verifies and packages the pinned source archives and Cabal revisions under
`.build/distribution`. Publish `pandoc-3.12.1-macos-arm64-source.tar.gz` and its
checksum alongside the app. The source includes Pandoc, GHC/runtime, linked
components, conservative alternatives where the stripped binary omits version
information, original notices, and a reconstruction helper. See
[`Dependencies/Pandoc-SOURCE.txt`](Dependencies/Pandoc-SOURCE.txt) for the source
inventory and upstream build-plan limitations. The app embeds the component
notices and provenance; packaging copies them next to its ZIP.

## Updating Pandoc

Update `Dependencies/pandoc.json` deliberately, including the asset digest from
the official GitHub release API. Update the corresponding notices and source
materials at the same time. Then rebuild and exercise the Markdown/document
viewers. Never substitute a Homebrew executable: it can link libraries outside
the bundle.

The initially verified 3.12.1 arm64 binary is about 192 MB uncompressed and links
only macOS system libraries. Its official download is about 42 MB. The binary
includes Pandoc's data files; it does not include TeX or user-provided filters.
