// botless-apple-model: lets the client use the language model of Apple
// Intelligence, which only Swift code can call.
//
//   botless-apple-model --probe     prints "available" or the reason why not
//   botless-apple-model             reads one JSON request on stdin:
//     {"system": "...", "messages": [{"role": "user", "text": "..."}], "schema": {...}?}
//   and writes one JSON object a line: {"text": "..."} for each piece, then
//   {"done": true} or {"error": "refused" | "too_long" | "..."}.
import Foundation

#if canImport(FoundationModels)
import FoundationModels
#endif

func emit(_ object: [String: Any]) {
    guard let data = try? JSONSerialization.data(withJSONObject: object) else { return }
    FileHandle.standardOutput.write(data + Data([10]))
}

#if canImport(FoundationModels)
@available(macOS 26.0, *)
struct Schema {
    var count = 0

    // Turns the part of JSON Schema that Botless uses into Apple's.
    mutating func convert(_ s: [String: Any]) -> DynamicGenerationSchema {
        if let options = s["anyOf"] as? [[String: Any]], let first = options.first(where: { $0["type"] as? String != "null" }) {
            return convert(first)
        }
        let type = (s["type"] as? String) ?? (s["type"] as? [String])?.first(where: { $0 != "null" }) ?? "string"
        switch type {
        case "object":
            count += 1
            let name = "Object\(count)"
            let all = s["properties"] as? [String: [String: Any]] ?? [:]
            let order = (s["required"] as? [String] ?? []) + all.keys.sorted()
            var seen = Set<String>()
            var properties: [DynamicGenerationSchema.Property] = []
            for key in order where seen.insert(key).inserted {
                guard let p = all[key] else { continue }
                properties.append(.init(name: key, description: p["description"] as? String, schema: convert(p)))
            }
            return DynamicGenerationSchema(name: name, properties: properties)
        case "array":
            return DynamicGenerationSchema(arrayOf: convert(s["items"] as? [String: Any] ?? [:]))
        case "integer":
            return DynamicGenerationSchema(type: Int.self)
        case "number":
            return DynamicGenerationSchema(type: Double.self)
        case "boolean":
            return DynamicGenerationSchema(type: Bool.self)
        default:
            return DynamicGenerationSchema(type: String.self)
        }
    }
}

@available(macOS 26.0, *)
func answer(_ request: [String: Any]) async {
    let system = request["system"] as? String ?? ""
    let messages = request["messages"] as? [[String: String]] ?? []
    // Earlier turns go in the prompt: a session cannot be given a past it did not have.
    var prompt = messages.last?["text"] ?? ""
    if messages.count > 1 {
        let past = messages.dropLast().map { ($0["role"] == "assistant" ? "You: " : "User: ") + ($0["text"] ?? "") }
        prompt = "Conversation so far:\n" + past.joined(separator: "\n") + "\n\nUser: " + prompt
    }
    do {
        let session = LanguageModelSession(instructions: system)
        if let s = request["schema"] as? [String: Any] {
            var builder = Schema()
            let schema = try GenerationSchema(root: builder.convert(s), dependencies: [])
            let response = try await session.respond(to: prompt, schema: schema)
            emit(["text": response.content.jsonString])
        } else {
            var sent = ""
            for try await part in session.streamResponse(to: prompt) {
                let text = part.content
                if text.hasPrefix(sent), text.count > sent.count {
                    emit(["text": String(text.dropFirst(sent.count))])
                    sent = text
                }
            }
        }
        emit(["done": true])
    } catch let error as LanguageModelSession.GenerationError {
        switch error {
        case .guardrailViolation, .refusal:
            emit(["error": "refused"])
        case .exceededContextWindowSize:
            emit(["error": "too_long"])
        default:
            emit(["error": String(describing: error)])
        }
    } catch {
        emit(["error": String(describing: error)])
    }
}
#endif

@main
struct Main {
    static func main() async {
        let probe = CommandLine.arguments.contains("--probe")
        #if canImport(FoundationModels)
        if #available(macOS 26.0, *) {
            switch SystemLanguageModel.default.availability {
            case .available:
                if probe {
                    print("available")
                    return
                }
                let input = FileHandle.standardInput.readDataToEndOfFile()
                guard let request = (try? JSONSerialization.jsonObject(with: input)) as? [String: Any] else {
                    emit(["error": "bad request"])
                    return
                }
                await answer(request)
                return
            case .unavailable(let reason):
                if probe { print("unavailable: \(reason)") } else { emit(["error": "unavailable"]) }
                return
            }
        }
        #endif
        if probe { print("unavailable: this system has no such model") } else { emit(["error": "unavailable"]) }
    }
}
