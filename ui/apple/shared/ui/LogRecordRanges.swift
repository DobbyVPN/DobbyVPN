import Foundation
#if os(iOS)
import UIKit
#elseif os(macOS)
import AppKit
#endif

// The attributed record identity is the mapping used by layout, reading anchors
// and accessibility. Message equality and paragraph boundaries do not identify records.
func logRecordRange(_ id: String, in text: NSAttributedString) -> NSRange? {
    var result: NSRange?
    text.enumerateAttribute(logRecordIDKey, in: NSRange(location: 0, length: text.length)) { value, range, stop in
        if value as? String == id { result = range; stop.pointee = true }
    }
    return result
}

struct LogHighlightMetrics {
    let markerDiameter: CGFloat
    let markerGap: CGFloat
    let totalWidth: CGFloat
}

func logHighlightLabel(_ highlight: DobbyLogHighlight) -> String {
    switch highlight {
    case .connected: return "Connected"
    case .warning: return "Warning"
    case .error: return "Error"
    case .neutral: return ""
    }
}

private func logHighlightColor(_ highlight: DobbyLogHighlight) -> PlatformColor {
    switch highlight {
    case .connected: return DobbyPalette.connected
    case .warning: return DobbyPalette.warning
    case .error: return DobbyPalette.error
    case .neutral: return DobbyPalette.muted
    }
}

private func logHighlightLabelSize(_ label: String) -> CGSize {
    (label as NSString).size(withAttributes: [.font: logFont])
}

func logHighlightMetrics(_ highlight: DobbyLogHighlight) -> LogHighlightMetrics {
    let pointSize = logFont.pointSize
    let markerDiameter = ceil(pointSize * 0.55)
    let markerGap = max(2, ceil(pointSize * 0.35))
    let trailingGap = max(4, ceil(pointSize * 0.45))
    let labelWidth = ceil(logHighlightLabelSize(logHighlightLabel(highlight)).width)
    return LogHighlightMetrics(markerDiameter: markerDiameter, markerGap: markerGap,
                               totalWidth: markerDiameter + markerGap + labelWidth + trailingGap)
}

#if os(iOS)
private func drawLogHighlightLabel(_ label: String, color: PlatformColor, at point: CGPoint) {
    let text = NSAttributedString(string: label, attributes: [.font: logFont, .foregroundColor: color])
    text.draw(at: point)
}

func drawLogHighlights(in view: UITextView, dirtyRect: CGRect) {
    guard let context = UIGraphicsGetCurrentContext() else { return }
    drawLogHighlightMarks(layoutManager: view.layoutManager, textStorage: view.textStorage,
                          textContainer: view.textContainer,
                          containerOrigin: CGPoint(x: view.textContainerInset.left, y: view.textContainerInset.top),
                          visibleRect: view.bounds, dirtyRect: dirtyRect, context: context)
}
#elseif os(macOS)
private func drawLogHighlightLabel(_ label: String, color: PlatformColor, at point: CGPoint) {
    let text = NSAttributedString(string: label, attributes: [.font: logFont, .foregroundColor: color])
    text.draw(at: point)
}

func drawLogHighlights(in view: NSTextView, dirtyRect: CGRect) {
    guard let storage = view.textStorage, let layout = view.layoutManager,
          let container = view.textContainer, let context = NSGraphicsContext.current?.cgContext else { return }
    drawLogHighlightMarks(layoutManager: layout, textStorage: storage, textContainer: container,
                          containerOrigin: view.textContainerOrigin,
                          visibleRect: view.visibleRect, dirtyRect: dirtyRect, context: context)
}
#endif

#if os(iOS)
func logText(_ entries: [DobbyLogEntry], traits: UITraitCollection) -> NSAttributedString {
    var result: NSAttributedString?
    traits.performAsCurrent {
        result = logText(entries)
    }
    return result ?? logText(entries)
}

func logTextAttributesMatch(_ attributed: NSAttributedString, _ storage: NSTextStorage) -> Bool {
    guard attributed.string == storage.string,
          attributed.length == storage.length else { return false }
    let full = NSRange(location: 0, length: attributed.length)
    let originalFontKey = NSAttributedString.Key("NSOriginalFont")
    var index = 0
    while index < full.length {
        var attributedRange = NSRange()
        var storageRange = NSRange()
        let left = attributed.attributes(
            at: index, longestEffectiveRange: &attributedRange, in: full
        )
        let right = storage.attributes(
            at: index, longestEffectiveRange: &storageRange, in: full
        )
        guard let leftFont = (left[originalFontKey] as? UIFont) ?? (left[.font] as? UIFont),
              let rightFont = (right[originalFontKey] as? UIFont) ?? (right[.font] as? UIFont),
              let leftColor = left[.foregroundColor] as? UIColor,
              let rightColor = right[.foregroundColor] as? UIColor,
              let leftStyle = left[.paragraphStyle] as? NSParagraphStyle,
              let rightStyle = right[.paragraphStyle] as? NSParagraphStyle,
              leftColor.isEqual(rightColor),
              leftFont.pointSize == rightFont.pointSize,
              leftFont.fontName == rightFont.fontName,
              leftFont.fontDescriptor.symbolicTraits == rightFont.fontDescriptor.symbolicTraits,
              leftStyle.lineSpacing == rightStyle.lineSpacing,
              leftStyle.firstLineHeadIndent == rightStyle.firstLineHeadIndent,
              (left[logHighlightKey] as? DobbyLogHighlight) ==
                  (right[logHighlightKey] as? DobbyLogHighlight),
              (left[logRecordIDKey] as? String) == (right[logRecordIDKey] as? String)
        else { return false }
        index = min(NSMaxRange(attributedRange), NSMaxRange(storageRange))
    }
    return true
}
#endif

private func drawLogHighlightMarks(layoutManager: NSLayoutManager, textStorage: NSTextStorage,
                                   textContainer: NSTextContainer, containerOrigin: CGPoint,
                                   visibleRect: CGRect, dirtyRect: CGRect, context: CGContext) {
    let visibleClip = visibleRect.intersection(dirtyRect)
    let clip = visibleClip.isNull || visibleClip.isEmpty ? dirtyRect : visibleClip
    guard !clip.isNull, !clip.isEmpty, textStorage.length > 0 else { return }
    layoutManager.ensureLayout(for: textContainer)
    var marks: [(Int, DobbyLogHighlight)] = []
    textStorage.enumerateAttribute(logHighlightKey, in: NSRange(location: 0, length: textStorage.length),
                                   options: []) { value, range, _ in
        if let highlight = value as? DobbyLogHighlight, range.location < textStorage.length {
            marks.append((range.location, highlight))
        }
    }
    guard !marks.isEmpty else { return }
    context.saveGState()
    defer { context.restoreGState() }
    context.clip(to: clip)
    for (characterIndex, highlight) in marks {
        let glyphRange = layoutManager.glyphRange(forCharacterRange: NSRange(location: characterIndex, length: 1),
                                                  actualCharacterRange: nil)
        guard glyphRange.length > 0 else { continue }
        let lineRect = layoutManager.lineFragmentRect(forGlyphAt: glyphRange.location, effectiveRange: nil)
        let lineInView = lineRect.offsetBy(dx: containerOrigin.x, dy: containerOrigin.y)
        guard lineInView.intersects(clip) else { continue }
        let firstGlyphRect = layoutManager.boundingRect(forGlyphRange: glyphRange, in: textContainer)
        let midY = (firstGlyphRect.height > 0 ? firstGlyphRect.midY : lineRect.midY) + containerOrigin.y
        let metrics = logHighlightMetrics(highlight)
        let color = logHighlightColor(highlight)
        let markerRect = CGRect(x: containerOrigin.x, y: midY - metrics.markerDiameter / 2,
                                width: metrics.markerDiameter, height: metrics.markerDiameter)
        context.setFillColor(color.cgColor)
        context.fillEllipse(in: markerRect)
        let label = logHighlightLabel(highlight)
        let labelPoint = CGPoint(x: markerRect.maxX + metrics.markerGap,
                                 y: midY - logHighlightLabelSize(label).height / 2)
        drawLogHighlightLabel(label, color: color, at: labelPoint)
    }
}
