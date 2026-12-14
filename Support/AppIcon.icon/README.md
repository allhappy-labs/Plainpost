# Plainpost app icon

`AppIcon.icon` is the one Icon Composer document for both apps: the iPhone target
(`Apps/PlainpostiOS`) and the Mac target (`Plainpost.xcodeproj`) both add it as a resource
with `ASSETCATALOG_COMPILER_APPICON_NAME = AppIcon`. Xcode compiles it into each bundle's
`Assets.car` (plus `AppIcon.icns` on macOS, which `CFBundleIconFile` names).

The artwork is full bleed: the system draws the rounded shape, so there is no border in
the art. Layers (vector SVG in `Assets/`), front to back: Flap, Pockets (left, right +
bottom), Interior (seal dot, dark wedge), over the blue gradient fill.

Edit it in Icon Composer (Xcode > Open Developer Tool > Icon Composer). Preview renders:

    "/Applications/Xcode.app/Contents/Applications/Icon Composer.app/Contents/Executables/ictool" \
      Support/AppIcon.icon --export-image --output-file out.png \
      --platform macOS --rendition Default --width 512 --height 512 --scale 1
