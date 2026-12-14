// System-audio capture for macOS 14.2+ using a Core Audio process tap.
// No virtual driver and no bot: the tap reads what the user hears.
//
// Build: see native/macos/build.sh. Requires NSAudioCaptureUsageDescription in
// the app's Info.plist; macOS asks the user for permission on first use.

import AVFoundation
import AudioToolbox
import CoreAudio
import Foundation

public typealias BotlessAudioCallback = @convention(c) (UInt, UnsafeMutablePointer<Int16>?, Int32) -> Void

enum TapError: Error, CustomStringConvertible {
    case os(String, OSStatus)
    case format(String)

    var description: String {
        switch self {
        case let .os(call, status): return "\(call) failed (OSStatus \(status))"
        case let .format(msg): return msg
        }
    }
}

final class SystemAudioTap {
    private var tapID = AudioObjectID(kAudioObjectUnknown)
    private var aggregateID = AudioObjectID(kAudioObjectUnknown)
    private var procID: AudioDeviceIOProcID?
    private let queue = DispatchQueue(label: "botless.system-audio-tap", qos: .userInitiated)
    private var sourceFormat: AVAudioFormat?
    private var converter: AVAudioConverter?
    private let targetFormat = AVAudioFormat(
        commonFormat: .pcmFormatInt16, sampleRate: 16000, channels: 1, interleaved: true)!
    private let callback: BotlessAudioCallback
    private let handle: UInt

    init(callback: @escaping BotlessAudioCallback, handle: UInt) {
        self.callback = callback
        self.handle = handle
    }

    func start() throws {
        // 1. A private, unmuted tap on every process's output.
        let description = CATapDescription(stereoGlobalTapButExcludeProcesses: [])
        description.uuid = UUID()
        description.isPrivate = true
        description.muteBehavior = .unmuted
        var status = AudioHardwareCreateProcessTap(description, &tapID)
        guard status == noErr else { throw TapError.os("AudioHardwareCreateProcessTap", status) }

        // 2. A private aggregate device that wraps the default output and the tap.
        let outputUID = try Self.defaultOutputDeviceUID()
        let aggregate: [String: Any] = [
            kAudioAggregateDeviceNameKey: "Botless system audio",
            kAudioAggregateDeviceUIDKey: UUID().uuidString,
            kAudioAggregateDeviceMainSubDeviceKey: outputUID,
            kAudioAggregateDeviceIsPrivateKey: true,
            kAudioAggregateDeviceIsStackedKey: false,
            kAudioAggregateDeviceTapAutoStartKey: true,
            kAudioAggregateDeviceSubDeviceListKey: [[kAudioSubDeviceUIDKey: outputUID]],
            kAudioAggregateDeviceTapListKey: [[
                kAudioSubTapDriftCompensationKey: true,
                kAudioSubTapUIDKey: description.uuid.uuidString,
            ]],
        ]
        status = AudioHardwareCreateAggregateDevice(aggregate as CFDictionary, &aggregateID)
        guard status == noErr else { throw TapError.os("AudioHardwareCreateAggregateDevice", status) }

        // 3. The tap's format, and a converter to 16 kHz mono s16.
        var asbd = AudioStreamBasicDescription()
        var size = UInt32(MemoryLayout<AudioStreamBasicDescription>.size)
        var address = AudioObjectPropertyAddress(
            mSelector: kAudioTapPropertyFormat,
            mScope: kAudioObjectPropertyScopeGlobal,
            mElement: kAudioObjectPropertyElementMain)
        status = AudioObjectGetPropertyData(tapID, &address, 0, nil, &size, &asbd)
        guard status == noErr else { throw TapError.os("kAudioTapPropertyFormat", status) }
        guard let source = AVAudioFormat(streamDescription: &asbd),
              let converter = AVAudioConverter(from: source, to: targetFormat)
        else { throw TapError.format("unsupported tap format") }
        sourceFormat = source
        self.converter = converter

        // 4. Start reading.
        status = AudioDeviceCreateIOProcIDWithBlock(&procID, aggregateID, queue) {
            [weak self] _, input, _, _, _ in
            self?.process(input)
        }
        guard status == noErr else { throw TapError.os("AudioDeviceCreateIOProcIDWithBlock", status) }
        status = AudioDeviceStart(aggregateID, procID)
        guard status == noErr else { throw TapError.os("AudioDeviceStart", status) }
    }

    func stop() {
        if aggregateID != kAudioObjectUnknown {
            AudioDeviceStop(aggregateID, procID)
            if let procID { AudioDeviceDestroyIOProcID(aggregateID, procID) }
            AudioHardwareDestroyAggregateDevice(aggregateID)
            aggregateID = AudioObjectID(kAudioObjectUnknown)
        }
        procID = nil
        if tapID != kAudioObjectUnknown {
            AudioHardwareDestroyProcessTap(tapID)
            tapID = AudioObjectID(kAudioObjectUnknown)
        }
    }

    private func process(_ data: UnsafePointer<AudioBufferList>) {
        guard let source = sourceFormat, let converter,
              let input = AVAudioPCMBuffer(pcmFormat: source, bufferListNoCopy: data, deallocator: nil),
              input.frameLength > 0
        else { return }
        let capacity = AVAudioFrameCount(Double(input.frameLength) * targetFormat.sampleRate / source.sampleRate) + 64
        guard let output = AVAudioPCMBuffer(pcmFormat: targetFormat, frameCapacity: capacity) else { return }
        var delivered = false
        var error: NSError?
        converter.convert(to: output, error: &error) { _, status in
            if delivered {
                status.pointee = .noDataNow
                return nil
            }
            delivered = true
            status.pointee = .haveData
            return input
        }
        guard error == nil, output.frameLength > 0, let channels = output.int16ChannelData else { return }
        callback(handle, channels[0], Int32(output.frameLength))
    }

    private static func defaultOutputDeviceUID() throws -> String {
        var deviceID = AudioObjectID(kAudioObjectUnknown)
        var size = UInt32(MemoryLayout<AudioObjectID>.size)
        var address = AudioObjectPropertyAddress(
            mSelector: kAudioHardwarePropertyDefaultSystemOutputDevice,
            mScope: kAudioObjectPropertyScopeGlobal,
            mElement: kAudioObjectPropertyElementMain)
        var status = AudioObjectGetPropertyData(
            AudioObjectID(kAudioObjectSystemObject), &address, 0, nil, &size, &deviceID)
        guard status == noErr else { throw TapError.os("DefaultSystemOutputDevice", status) }

        var uid: Unmanaged<CFString>?
        size = UInt32(MemoryLayout<Unmanaged<CFString>?>.size)
        address.mSelector = kAudioDevicePropertyDeviceUID
        status = AudioObjectGetPropertyData(deviceID, &address, 0, nil, &size, &uid)
        guard status == noErr, let uid else { throw TapError.os("DeviceUID", status) }
        return uid.takeRetainedValue() as String
    }
}

private var current: SystemAudioTap?
private let lock = NSLock()

@_cdecl("botless_tap_start")
public func botless_tap_start(
    _ callback: BotlessAudioCallback, _ handle: UInt,
    _ errorBuffer: UnsafeMutablePointer<CChar>?, _ errorLength: Int32
) -> Int32 {
    lock.lock()
    defer { lock.unlock() }
    current?.stop()
    let tap = SystemAudioTap(callback: callback, handle: handle)
    do {
        try tap.start()
        current = tap
        return 0
    } catch {
        tap.stop()
        if let errorBuffer, errorLength > 0 {
            let message = Array(String(describing: error).utf8CString.prefix(Int(errorLength) - 1)) + [0]
            message.withUnsafeBufferPointer { errorBuffer.update(from: $0.baseAddress!, count: $0.count) }
        }
        return -1
    }
}

@_cdecl("botless_tap_stop")
public func botless_tap_stop() {
    lock.lock()
    defer { lock.unlock() }
    current?.stop()
    current = nil
}
