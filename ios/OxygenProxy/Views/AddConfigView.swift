import SwiftUI
import UIKit

struct AddConfigView: View {
    @EnvironmentObject var tunnelManager: TunnelManager
    @Environment(\.dismiss) private var dismiss

    @State private var urlText = ""
    @State private var isLoading = false
    @State private var errorMessage: String?
    @State private var didSave = false

    private var canSubmit: Bool {
        !urlText.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty && !isLoading
    }

    var body: some View {
        NavigationView {
            VStack(spacing: 24) {
                Text("Добавить конфигурацию")
                    .font(OxyFont.heading(20))
                    .foregroundColor(OxyColor.textPrimary)
                    .padding(.top, 12)

                VStack(alignment: .leading, spacing: 8) {
                    Text("Ссылка конфигурации")
                        .font(OxyFont.body(12))
                        .foregroundColor(OxyColor.textSecondary)

                    TextField(
                        "",
                        text: $urlText,
                        prompt: Text("Вставьте ссылку конфигурации").foregroundColor(OxyColor.textSecondary)
                    )
                    .font(OxyFont.mono(14))
                    .foregroundColor(OxyColor.textPrimary)
                    .padding(.horizontal, 14)
                    .frame(height: 56)
                    .background(Color(red: 26.0 / 255, green: 26.0 / 255, blue: 26.0 / 255))
                    .overlay(Rectangle().stroke(OxyColor.border, lineWidth: OxyMetrics.borderWidth))
                    .disabled(didSave)
                    .autocapitalization(.none)
                    .disableAutocorrection(true)
                    .keyboardType(.URL)
                }

                Button(action: {
                    if let clipboardText = UIPasteboard.general.string {
                        urlText = clipboardText
                    }
                }) {
                    Text("Вставить из буфера")
                        .font(OxyFont.mono(13))
                        .foregroundColor(OxyColor.textPrimary)
                        .padding(.horizontal, 20)
                        .padding(.vertical, 10)
                        .overlay(
                            RoundedRectangle(cornerRadius: 8)
                                .stroke(OxyColor.textPrimary, lineWidth: OxyMetrics.borderWidth)
                        )
                }
                .disabled(didSave)

                if let errorMessage {
                    Text(errorMessage)
                        .font(OxyFont.body(13, weight: .bold))
                        .foregroundColor(OxyColor.danger)
                        .multilineTextAlignment(.center)
                }

                Spacer()

            
                Button(isLoading ? "Загрузка…" : "Подключить") {
                    Task {
                        await submit()
                        if didSave {
                            await tunnelManager.connect()
                            dismiss()
                        }
                    }
                }
                .buttonStyle(OxyFilledButtonStyle(isEnabled: canSubmit))
                .disabled(!canSubmit)
            }
            
            .padding(20)
            .background(OxyColor.background.ignoresSafeArea())
            .toolbar {
                ToolbarItem(placement: .navigationBarTrailing) {
                    Button("Закрыть") { dismiss() }
                        .foregroundColor(OxyColor.textPrimary)
                }
            }
        }
        .navigationViewStyle(.stack)
    }

    private func submit() async {
        errorMessage = nil
        isLoading = true
        defer { isLoading = false }
        do {
            let config = try await ConfigFetcher.fetchConfig(from: urlText)
            try await tunnelManager.saveConfig(rawText: config)
            didSave = true
        } catch {
            errorMessage = error.localizedDescription
        }
    }
}
