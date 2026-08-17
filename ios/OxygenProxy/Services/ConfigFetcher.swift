import Foundation

enum ConfigFetchError: LocalizedError {
    case invalidURL
    case server(String)
    case invalidResponse
    case network(Error)

    var errorDescription: String? {
        switch self {
        case .invalidURL:
            return "Ссылка некорректна."
        case .server(let message):
            return message
        case .invalidResponse:
            return "Сервер вернул неверный ответ."
        case .network(let error):
            return error.localizedDescription
        }
    }
}

/// Fetches a WireGuard config from the Oxygen Proxy API, given the full
/// link the user pasted (e.g. `https://oxyproxy.online:8443/api/config?token=XXX`).
enum ConfigFetcher {
    private struct APIResponse: Decodable {
        let status: String
        let config: String?
        let message: String?
    }

    static func fetchConfig(from urlString: String) async throws -> String {
        let trimmed = urlString.trimmingCharacters(in: .whitespacesAndNewlines)
        guard let url = URL(string: trimmed), url.scheme == "https" else {
            throw ConfigFetchError.invalidURL
        }

        let data: Data
        let response: URLResponse
        do {
            (data, response) = try await URLSession.shared.data(from: url)
        } catch {
            throw ConfigFetchError.network(error)
        }

        guard let httpResponse = response as? HTTPURLResponse, httpResponse.statusCode == 200 else {
            throw ConfigFetchError.invalidResponse
        }

        let decoded: APIResponse
        do {
            decoded = try JSONDecoder().decode(APIResponse.self, from: data)
        } catch {
            throw ConfigFetchError.invalidResponse
        }

        guard decoded.status == "ok", let config = decoded.config, !config.isEmpty else {
            throw ConfigFetchError.server(decoded.message ?? "Не удалось получить конфигурацию.")
        }

        return config
    }
}
