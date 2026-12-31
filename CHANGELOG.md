# Changelog

All notable changes to Trialvera are listed here. The format follows
[Keep a Changelog](https://keepachangelog.com/en/1.1.0/).

## 2026-12-31

### Changed

- The MCP instructions, tool descriptions, notices and errors state facts only.

## 2026-12-27

### Changed

- Without "Remember key on this device" the AI key is no longer kept after a page reload, as in Corpova.

## 2026-12-25

### Added

- Gemini Helium can be selected. Gemini 4 Hydrogen stays the default, because Helium answered only 1 of 10 test requests.
- The command dialog shows whether an AI key is set and has its own "Clear key" button.
- The AI summary says which trials it was written from when a search has more than 60.

### Changed

- Claude Sonnet 5.6 is the default Anthropic model. Opus 5.6 replaces Opus 5.5 in the list.
- "Forget key" is now called "Clear key", as in Corpova, and confirms that the key was removed.

## 2026-12-22

### Changed

- The daily limit message says when the limit resets and that all Pubvera apps share it.
- Other refused requests show the server's message under "Not available".

### Fixed

- The image build no longer reuses a cached package layer, so security fixes such as busybox 1.37.0-r35 are installed.

### Removed

- Texts about plans and upgrades: Pubvera is free.
