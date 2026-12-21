// Minimal Linux TCP listener for the Relay C++ buildpack.
#include <arpa/inet.h>
#include <cstdlib>
#include <sys/socket.h>
#include <unistd.h>

int main() {
    const char* port = std::getenv("PORT");
    if (!port) return 1;
    int server = socket(AF_INET, SOCK_STREAM, 0);
    if (server < 0) return 1;
    int enabled = 1;
    setsockopt(server, SOL_SOCKET, SO_REUSEADDR, &enabled, sizeof(enabled));
    sockaddr_in addr{};
    addr.sin_family = AF_INET;
    addr.sin_addr.s_addr = htonl(INADDR_ANY);
    addr.sin_port = htons(static_cast<unsigned short>(std::atoi(port)));
    if (bind(server, reinterpret_cast<sockaddr*>(&addr), sizeof(addr)) || listen(server, 64)) return 1;
    for (;;) {
        int client = accept(server, nullptr, nullptr);
        if (client < 0) return 1;
        send(client, "hello from C++\n", 15, MSG_NOSIGNAL);
        close(client);
    }
}
