#!/usr/bin/env swift
// Generates DriveRelay's native macOS AppIcon.icns using CoreGraphics/AppKit + iconutil.
// Usage: swift make-icon.swift /path/to/AppIcon.icns

import Foundation
import AppKit
import CoreGraphics

guard CommandLine.arguments.count == 2 else {
    fputs("usage: make-icon.swift <output.icns>\n", stderr)
    exit(2)
}

let outputICNS = URL(fileURLWithPath: CommandLine.arguments[1])
let tmpDir = FileManager.default.temporaryDirectory.appendingPathComponent("driverelay-icon-\(UUID().uuidString)")
let iconset = tmpDir.appendingPathComponent("AppIcon.iconset")
try FileManager.default.createDirectory(at: iconset, withIntermediateDirectories: true)
defer { try? FileManager.default.removeItem(at: tmpDir) }

func renderIcon(pixels: Int) -> Data {
    let size = CGFloat(pixels)
    let colorSpace = CGColorSpaceCreateDeviceRGB()
    guard let ctx = CGContext(
        data: nil,
        width: pixels,
        height: pixels,
        bitsPerComponent: 8,
        bytesPerRow: 0,
        space: colorSpace,
        bitmapInfo: CGImageAlphaInfo.premultipliedLast.rawValue
    ) else {
        fatalError("failed to create CGContext")
    }

    ctx.setAllowsAntialiasing(true)
    ctx.setShouldAntialias(true)

    // macOS squircle inset (standard Big Sur+ ~80% grid)
    let pad = size * 0.095
    let rect = CGRect(x: pad, y: pad, width: size - 2 * pad, height: size - 2 * pad)
    let corner = rect.width * 0.225
    let squircle = CGPath(roundedRect: rect, cornerWidth: corner, cornerHeight: corner, transform: nil)

    // Subtle elevation shadow
    ctx.saveGState()
    ctx.setShadow(offset: CGSize(width: 0, height: -size * 0.015), blur: size * 0.04, color: CGColor(red: 0, green: 0, blue: 0, alpha: 0.35))
    ctx.addPath(squircle)
    ctx.setFillColor(CGColor(red: 0.06, green: 0.38, blue: 0.33, alpha: 1.0))
    ctx.fillPath()
    ctx.restoreGState()

    // Emerald-teal rich diagonal gradient fill
    ctx.saveGState()
    ctx.addPath(squircle)
    ctx.clip()
    let colors = [
        CGColor(red: 0.04, green: 0.24, blue: 0.22, alpha: 1.0),
        CGColor(red: 0.07, green: 0.44, blue: 0.38, alpha: 1.0),
        CGColor(red: 0.16, green: 0.72, blue: 0.62, alpha: 1.0),
    ] as CFArray
    if let grad = CGGradient(colorsSpace: colorSpace, colors: colors, locations: [0.0, 0.55, 1.0]) {
        ctx.drawLinearGradient(
            grad,
            start: CGPoint(x: rect.minX, y: rect.minY),
            end: CGPoint(x: rect.maxX, y: rect.maxY),
            options: []
        )
    }

    // Subtle top specular highlight
    let highlight = CGRect(x: rect.minX - rect.width * 0.1, y: rect.midY + rect.height * 0.12, width: rect.width * 1.2, height: rect.height * 0.7)
    ctx.setFillColor(CGColor(red: 1, green: 1, blue: 1, alpha: 0.09))
    ctx.fillEllipse(in: highlight)
    ctx.restoreGState()

    // Crisp white minimalist USB flash drive body
    let cx = size * 0.5
    let bodyW = size * 0.30
    let bodyH = size * 0.34
    let bodyX = cx - bodyW * 0.5
    let bodyY = size * 0.22
    let bodyRect = CGRect(x: bodyX, y: bodyY, width: bodyW, height: bodyH)
    let bodyPath = CGPath(roundedRect: bodyRect, cornerWidth: size * 0.045, cornerHeight: size * 0.045, transform: nil)
    ctx.addPath(bodyPath)
    ctx.setFillColor(CGColor(red: 1, green: 1, blue: 1, alpha: 0.96))
    ctx.fillPath()

    // USB metallic connector neck (slightly darker silver/white)
    let neckW = size * 0.175
    let neckH = size * 0.10
    let neckRect = CGRect(x: cx - neckW * 0.5, y: bodyY + bodyH - size * 0.01, width: neckW, height: neckH)
    let neckPath = CGPath(roundedRect: neckRect, cornerWidth: size * 0.018, cornerHeight: size * 0.018, transform: nil)
    ctx.addPath(neckPath)
    ctx.setFillColor(CGColor(red: 0.88, green: 0.96, blue: 0.94, alpha: 0.92))
    ctx.fillPath()

    // Two connector pins inside the neck
    let pinW = size * 0.032
    let pinH = size * 0.036
    let pinY = neckRect.minY + neckH * 0.36
    ctx.setFillColor(CGColor(red: 0.06, green: 0.38, blue: 0.33, alpha: 0.85))
    ctx.fill(CGRect(x: cx - neckW * 0.27 - pinW * 0.5, y: pinY, width: pinW, height: pinH))
    ctx.fill(CGRect(x: cx + neckW * 0.27 - pinW * 0.5, y: pinY, width: pinW, height: pinH))

    // Status LED dot on the drive body
    let dotR = size * 0.028
    ctx.setFillColor(CGColor(red: 0.12, green: 0.65, blue: 0.55, alpha: 1.0))
    ctx.fillEllipse(in: CGRect(x: cx - dotR, y: bodyY + bodyH * 0.26 - dotR, width: dotR * 2, height: dotR * 2))

    // Subtle relay arcs above the USB drive (network-to-USB symbol)
    ctx.setStrokeColor(CGColor(red: 1, green: 1, blue: 1, alpha: 0.92))
    ctx.setLineCap(.round)
    let arcCenter = CGPoint(x: cx, y: bodyY + bodyH + neckH - size * 0.02)
    for (radiusMult, widthMult, alpha): (CGFloat, CGFloat, CGFloat) in [(0.11, 0.028, 0.95), (0.185, 0.026, 0.72)] {
        ctx.setStrokeColor(CGColor(red: 1, green: 1, blue: 1, alpha: alpha))
        ctx.setLineWidth(size * widthMult)
        ctx.addArc(center: arcCenter, radius: size * radiusMult, startAngle: .pi * 0.24, endAngle: .pi * 0.76, clockwise: false)
        ctx.strokePath()
    }

    // Subtle inner rim
    ctx.addPath(squircle)
    ctx.setStrokeColor(CGColor(red: 1, green: 1, blue: 1, alpha: 0.18))
    ctx.setLineWidth(max(1, size * 0.006))
    ctx.strokePath()

    guard let cgImage = ctx.makeImage() else { fatalError("makeImage failed") }
    let rep = NSBitmapImageRep(cgImage: cgImage)
    guard let png = rep.representation(using: .png, properties: [:]) else { fatalError("png encode failed") }
    return png
}

let specs: [(String, Int)] = [
    ("icon_16x16.png", 16),
    ("icon_16x16@2x.png", 32),
    ("icon_32x32.png", 32),
    ("icon_32x32@2x.png", 64),
    ("icon_128x128.png", 128),
    ("icon_128x128@2x.png", 256),
    ("icon_256x256.png", 256),
    ("icon_256x256@2x.png", 512),
    ("icon_512x512.png", 512),
    ("icon_512x512@2x.png", 1024),
]

for (name, px) in specs {
    try renderIcon(pixels: px).write(to: iconset.appendingPathComponent(name))
}

let proc = Process()
proc.executableURL = URL(fileURLWithPath: "/usr/bin/iconutil")
proc.arguments = ["-c", "icns", "-o", outputICNS.path, iconset.path]
try proc.run()
proc.waitUntilExit()
if proc.terminationStatus != 0 {
    fputs("iconutil failed with status \(proc.terminationStatus)\n", stderr)
    exit(proc.terminationStatus)
}
