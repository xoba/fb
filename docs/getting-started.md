# Getting started

fb requires an Apple Silicon Mac running macOS 26 or later. Everything it needs,
including its document converter, is inside the app.

## Opening files and folders

Any of these opens a file or folder in fb:

- Choose **File > Open** (⌘O), or click the folder button in the toolbar.
- Drag items from Finder onto a fb window. The first item opens in that window, and any
  others open in their own windows.
- In Finder, choose **Open With > fb** from the Control-click menu.
- Open from the terminal, as described [below](#opening-from-the-terminal).

Opening or dragging a file only changes what you are viewing. The file stays where it
is: nothing is imported, moved, or uploaded.

## Windows

Each window has its own history, like a browser tab. **File > New fb Window** opens another
at your last location, and links opened in a new window keep any anchor they name.

fb reopens your last local file or folder the next time you start it. Help pages and
online documents stay out of **Open Recent** and do not change where fb starts.

## Following links

Click a file or folder to open it in the same window. Use the toolbar's Back and Forward
buttons, ⌘\[ and ⌘\], or a two-finger swipe to move through your history.

Links to [online Markdown](linking.md#online-markdown) open in fb. Ordinary web pages
open in your default browser and email addresses open in your mail app. Hover over a
link to see its destination at the bottom of the window.

See [Navigating](navigating.md) for everything else in the toolbar and menus.

## Opening from the terminal

The Homebrew installation includes an `fb` command:

```sh
fb                                   # the current folder
fb README.md
fb 'main.go#L55'                     # line 55
fb 'main.go#L55-L65'                 # lines 55 through 65
fb "My notes.md" /path/to/folder
fb https://docs.agentmail.to/agent-onboarding.md
```

Mix local paths and Markdown URLs in one command to open them in separate windows.
Quote paths containing spaces and URLs containing `?` or `&`.

`fb --version` shows which version of the app the command opens, and `fb --help` lists the
options. To open a file whose name starts with `-`, put `--` before it: `fb -- -notes.md`.

If you downloaded the app directly, link the command onto your `PATH`:

```sh
sudo mkdir -p /usr/local/bin
sudo ln -s /Applications/fb.app/Contents/Resources/bin/fb /usr/local/bin/fb
```

You can also open a file with `open -b com.xoba.fb.app -- README.md`. To jump to
[a line or range](linking.md#links-to-lines), use `fb` because macOS's `open` treats
`#` as part of the filename. The app's `fb://` addresses are private to its own windows.

## Installing and updating

Install with [Homebrew](https://brew.sh), or download the app from
[GitHub Releases](https://github.com/xoba/fb/releases/latest) and move it to your
Applications folder. Homebrew is optional.

```sh
brew install --cask xoba/tap/fb
brew upgrade --cask xoba/tap/fb
```

## Next steps

- [Navigating](navigating.md)
- [All file types](file-types/index.md)
- [Back to fb Help](index.md)
