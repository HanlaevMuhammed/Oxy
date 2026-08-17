import Foundation

/// Live tunnel statistics, refreshed on a timer from the Network Extension.
struct ConnectionStats: Equatable {
    var bytesReceived: UInt64 = 0
    var bytesSent: UInt64 = 0
    var connectedSince: Date?

    var elapsed: TimeInterval {
        guard let connectedSince else { return 0 }
        return max(0, Date().timeIntervalSince(connectedSince))
    }

    /// "00:00:00" (HH:MM:SS).
    var formattedClock: String {
        let total = Int(elapsed)
        let hours = total / 3600
        let minutes = (total % 3600) / 60
        let seconds = total % 60
        return String(format: "%02d:%02d:%02d", hours, minutes, seconds)
    }

    /// Auto-scaling B → KB → MB.
    private static func formattedBytes(_ bytes: UInt64) -> String {
        if bytes < 1024 {
            return "\(bytes) B"
        }
        let kb = Double(bytes) / 1024
        if kb < 1024 {
            return String(format: "%.1f KB", kb)
        }
        let mb = kb / 1024
        return String(format: "%.1f MB", mb)
    }

    var formattedReceived: String { Self.formattedBytes(bytesReceived) }
    var formattedSent: String { Self.formattedBytes(bytesSent) }
}
