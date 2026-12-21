import Foundation
import AVFoundation
import UIKit

/// 音频保活：后台播放一段几乎听不见的循环低频音，保持 App 进程不被系统挂起。
final class AudioKeepAlive {
    static let shared = AudioKeepAlive()

    private var player: AVAudioPlayer?
    private(set) var running = false
    var onStateChange: ((Bool, String) -> Void)?
    private var wavURL: URL?

    private init() {
        let nc = NotificationCenter.default
        nc.addObserver(self, selector: #selector(interrupted(_:)), name: AVAudioSession.interruptionNotification, object: nil)
        nc.addObserver(self, selector: #selector(routeChanged(_:)), name: AVAudioSession.routeChangeNotification, object: nil)
    }

    /// 生成 1 秒极低幅度的 220Hz PCM WAV（约 -63 dB，实际听不见），用于无限循环播放。
    private func ensureWavFile() -> URL {
        if let u = wavURL, FileManager.default.fileExists(atPath: u.path) { return u }
        let fm = FileManager.default
        let support = fm.urls(for: .applicationSupportDirectory, in: .userDomainMask).first!
        try? fm.createDirectory(at: support, withIntermediateDirectories: true)
        let url = support.appendingPathComponent("wb_keepalive.wav")
        wavURL = url

        let sampleRate = 44100
        let frames = sampleRate
        let dataBytes = frames * 2
        var data = Data(capacity: 44 + dataBytes)
        var h = [UInt8](repeating: 0, count: 44)
        func put32(_ v: UInt32, _ off: Int) {
            h[off] = UInt8(v & 0xff); h[off + 1] = UInt8((v >> 8) & 0xff)
            h[off + 2] = UInt8((v >> 16) & 0xff); h[off + 3] = UInt8((v >> 24) & 0xff)
        }
        func put16(_ v: UInt16, _ off: Int) {
            h[off] = UInt8(v & 0xff); h[off + 1] = UInt8((v >> 8) & 0xff)
        }
        h[0] = 0x52; h[1] = 0x49; h[2] = 0x46; h[3] = 0x46        // RIFF
        put32(UInt32(36 + dataBytes), 4)
        h[8] = 0x57; h[9] = 0x41; h[10] = 0x56; h[11] = 0x45    // WAVE
        h[12] = 0x66; h[13] = 0x6d; h[14] = 0x74; h[15] = 0x20   // fmt
        put32(16, 16)
        put16(1, 20)                                            // PCM
        put16(1, 22)                                            // mono
        put32(UInt32(sampleRate), 24)
        put32(UInt32(sampleRate * 2), 28)
        put16(2, 32)
        put16(16, 34)
        h[36] = 0x64; h[37] = 0x61; h[38] = 0x74; h[39] = 0x61   // data
        put32(UInt32(dataBytes), 40)
        data.append(contentsOf: h)

        var samples = [Int16](repeating: 0, count: frames)
        let amp = 24.0   // 24 / 32767 ≈ -63 dB
        for i in 0..<frames {
            let t = Double(i) / Double(sampleRate)
            samples[i] = Int16((amp * sin(2.0 * Double.pi * 220.0 * t)).rounded())
        }
        samples.withUnsafeBytes { bytes in
            data.append(contentsOf: bytes)
        }
        try? data.write(to: url)
        return url
    }

    private func notify(_ running: Bool, _ message: String) {
        self.running = running
        if Thread.isMainThread {
            onStateChange?(running, message)
        } else {
            DispatchQueue.main.async { [weak self] in self?.onStateChange?(running, message) }
        }
    }

    @discardableResult
    func start() -> Bool {
        if player?.isPlaying == true {
            running = true
            return true
        }
        player?.stop()
        player = nil
        let wav = ensureWavFile()
        let session = AVAudioSession.sharedInstance()
        do {
            try session.setCategory(.playback, mode: .default, options: [.mixWithOthers])
            try session.setActive(true)
        } catch {
            NSLog("[keepalive] audio session: %@", String(describing: error))
        }
        do {
            let p = try AVAudioPlayer(contentsOf: wav)
            p.numberOfLoops = -1
            p.volume = 1.0
            p.prepareToPlay()
            let ok = p.play()
            player = p
            notify(ok, ok ? "音频保活运行中" : "音频保活播放失败")
            return ok
        } catch {
            NSLog("[keepalive] player: %@", String(describing: error))
            notify(false, "音频保活启动失败")
            return false
        }
    }

    func stop() {
        player?.stop()
        player = nil
        try? AVAudioSession.sharedInstance().setActive(false, options: [.notifyOthersOnDeactivation])
        notify(false, "音频保活已关闭")
    }

    func setEnabled(_ enabled: Bool) {
        if enabled { _ = start() } else { stop() }
    }

    private func onMain(_ block: @escaping () -> Void) {
        if Thread.isMainThread { block() } else { DispatchQueue.main.async(execute: block) }
    }

    @objc private func interrupted(_ n: Notification) {
        guard let info = n.userInfo,
              let raw = info[AVAudioSessionInterruptionTypeKey] as? UInt,
              let type = AVAudioSession.InterruptionType(rawValue: raw) else { return }
        onMain { [weak self] in
            guard let self else { return }
            if type == .began {
                // 被电话等打断：系统会暂停；结束后尝试恢复。
                self.running = false
            } else {
                let optRaw = (info[AVAudioSessionInterruptionOptionKey] as? UInt) ?? 0
                let opt = AVAudioSession.InterruptionOptions(rawValue: optRaw)
                if opt.contains(.shouldResume), let p = self.player {
                    try? AVAudioSession.sharedInstance().setActive(true)
                    self.running = p.play()
                }
            }
        }
    }

    @objc private func routeChanged(_ n: Notification) {
        guard let raw = n.userInfo?[AVAudioSessionRouteChangeReasonKey] as? UInt,
              let reason = AVAudioSession.RouteChangeReason(rawValue: raw) else { return }
        guard reason == .oldDeviceUnavailable else { return }
        onMain { [weak self] in
            guard let self, self.running else { return }
            // 耳机拔出：系统可能暂停音频，重新播放以保持后台存活。
            self.player?.play()
        }
    }
}
