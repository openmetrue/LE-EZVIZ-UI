# LE-EZVIZ-UI

A web interface for EZVIZ cameras that do not expose local RTSP. Built on [LE-EZVIZ-VS](https://github.com/LethalEthan/LE-EZVIZ-VS).

## Rationale

EZVIZ HP2 and similar devices do not provide a local RTSP endpoint. Live video is available only through the official mobile application. Time from launching the app to a usable frame is ~15 seconds: splash screen, device list, then a second confirmation to start viewing.

Extraction of the media stream from the EZVIZ cloud API is implemented in [LE-EZVIZ-VS](https://github.com/LethalEthan/LE-EZVIZ-VS) (LethalEthan). This repository adds the `ezvizd` daemon (`web/`): on-demand Live as HEVC over HTTP fMP4, account sign-in, clip downloads (Save → straight to your device), and battery history.

![Live player demo](demo.gif)

Build and deployment: [`web/README.md`](web/README.md).

## Install

Linux amd64 with systemd. Binaries come from [GitHub Releases](https://github.com/openmetrue/LE-EZVIZ-UI/releases); the script below fetches the latest:

```sh
curl -fsSL https://github.com/openmetrue/LE-EZVIZ-UI/releases/latest/download/install.sh | sudo bash
```

That installs `/opt/ezvizd/{ezvizd,le-ezviz-vs}`, enables `ezvizd.service`, and adds nginx `location /ezviz/` when nginx is present. Live is served over HTTP, so no extra inbound ports are needed. Existing `config.json` is left in place. Then open the site once and sign in with your EZVIZ account — the first sign-in binds it; there is no separate site password.

Pin a version:

```sh
curl -fsSL https://github.com/openmetrue/LE-EZVIZ-UI/releases/download/v1.1.0/install.sh \
  | sudo EZVIZ_VERSION=v1.1.0 bash
```

Publishing a build: tag and push (`git tag vX.Y.Z && git push origin vX.Y.Z`). The release carries `ezvizd-linux-amd64`, `le-ezviz-vs-linux-amd64`, `ezvizd.service`, `install.sh`, `VERSION` and `sha256sums.txt` — the names `install.sh` downloads.

### Notes

- Live is HEVC over HTTP fMP4 (no HLS, no WebRTC), played with MediaSource.
- Save remuxes the ring buffer (from stream start, up to `-ring` seconds) into a full-res MP4 and downloads it straight to the device. Nothing is kept on the server.
- Bridge supports **MPEG-PS only** (HP2 and similar); RTP payload decode is not used — use upstream LE-EZVIZ-VS for RTP-only models.
- Stream-client patches are listed in [`web/README.md`](web/README.md); the rest of the repository root is upstream.

The original LE-EZVIZ-VS README follows.

---

# LE-EZVIZ Video Stream

LE-EZVIZ-VS, this is a piece of my wider project of creating a fully fledged program to control and connect to EZVIZ cameras in my own implementation. I have many modules as it makes testing easier and more will be released when ready. I am releasing this to hopefully spur on more development and get more help and hands on with the streaming implementation as not much is out there.

Modern EZVIZ cameras have locked down their management ports which is disappointing. I want to record these streams or use them for home automation and using AI to detect faces and objects as I am sure many others want to do as well. It would not only be cheaper and more versatile for them and us to have the option of re-enabling those ports and having local control, it would save them costs of them having to stream and re-encode video streams and would also give us higher bitrate streams rather than cutting it down for internet transmission but I digress.

I have developed an example of connecting to EZVIZ Video Management System. I'll delve into a little on how it works, during the login flow it gives a VTM address you connect to for video streams, VTM I believe stands for Video Transmission Manangement. VTM as I observe is a load balancer that then points you to a VTDU (I believe this means Video Transmission Data/Distribution Unit) that is the server that streams the video feed.

## Compatability (WIP)

Key | ✅ = supported | ❌ = Not supported (WIP) | ❓= Unknown/May work (If you test create an issue)

| Models  | Codec | Support Video | Support Audio |
| ------- | ----- | ------------- | ------------- |
| DB1     | ❓    | ❓            | ❓            |
| DB2     | ❓    | ❓            | ❓            |
| HP2     | PS    | ✅            | ✅            |
| HP3     | RTP   | ✅            | ❌            |
| CB3-R1  | PS    | ✅            | ✅            |
| CB3-R2  | ❓    | ❓            | ❓            |
| CB2     | PS    | ✅            | ✅            |
| CB1     | PS    | ✅            | ✅            |
| E/CB5   | RTP   | ✅            | ❌            |
| CP1     | PS    | ✅            | ✅            |
| CP1 pro | ❓    | ❓            | ❓            |
| CP2     | PS    | ✅            | ✅            |
| C6N     | PS    | ✅            | ✅            |
| CB8     | RTP   | ✅            | ❌            |
| HB8     | RTP   | ✅            | ❌            |
| HB3     | ❓    | ❓            | ❓            |
| BC1     | ❓    | ❓            | ❓            |
| H9c     | RTP   | ✅            | ❌            |

## Limitations

Currently encryption is unsupported, I have a decent idea on how it works. I do have bits of information missing. My expertise in using x64dbg is limited but I am always looking into it.

RTP audio is WIP, re-streaming to other formats is on the to-do list, network stability can affect the decoding of the TCP stream no live demuxer/retransmission/FEC is implemented

As seen with the VTM packet format the channel depicts whether it is an encrypted message or stream (0x00 for unencrypted message and 0x01 for unecrypted stream, 0x0a for encrypted message and 0x0b for encrypted stream), most of the time it is encrypted but some do not use it which is mainly older cameras. There are effectively 2 layers of encryption as you may guess from the Image/Video Encryption option. There is E2EE with VTM/VTDU which is still yet to be implemented and then the stream is encrypted with the password you set. The E2EE is ECDHE with Prime-256 curve, the stream I believe is AES-128 I am unsure which cipher mode it is but we'll cross the encryption bridge when we have a good foundation.

As I am only one person looking into this and not seeing much else online, information is quite scarce and with a limited amount of tools and knowledge I cannot provide a 100% implementation yet. That is why I am releasing this in it's current state to share my knowledge and induce collaboration and work on this so we can reimplement video streaming capabilities that we should have access to.

## What currently works

This fork targets **MPEG-PS** cameras (HP2 and similar). RTP payload decode is not used; use upstream LE-EZVIZ-VS if you need H.265 RTP models.

## If you want to help

If you want to help contribute, provide information or reimplement in another language it would be highly appreciated, feel free to join my [discord](https://discord.gg/3k5eBGsBkN) and if you need any pointers or help on where to look that's the best place to go to so we can give updates and share information. If you are creating a reimplementation let me know on github or discord and I'll create a list and add it to the repo or if you want to become a collaborator and create a branch. Remember to not include any sensitive information such as your keys, serials, tokens, password and any other kind of account information.

## To compile and run

Download [golang](https://go.dev/dl/) and install, open terminal and run `go build`. To use and run `./le-ezviz-vs -email="your@email.com" -password="password"` with no deviceSerial provided it will list all your devices, to have it begin the stream which for now doesn't do much but is a PoC for now add -deviceSerial like so `./le-ezviz-vs -email="your@email.com" -password="password" -deviceSerial="BC0123456"`

This will begin the stream and start spitting out the first 64 bytes of packets and their sequence. The stream may end after a while as I haven't setup the keepalive timer yet, the code isn't perfect and things will change but it does illustrate the things I have researched.

## My methods of reverse engineering

I have used a multitude of programs to help aid my efforts as listed below, research into different types of protocols and video formats also helped. What helped the most was packet analysis and finding bits and pieces of information and patterns along with looking at headers, structs and enums in ghidra.

* Ghidra
* x64dbg
* IEChooser
* Wireshark
* Charles Proxy
* MITMProxy
* Coffee, lots and lots of it
* Sleepless nights
* Shower thoughts
* Proxifier
* IDA
* Notepad++ and HxD
* MPEG-PS analyser
