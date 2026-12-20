package cat.hichamlaaouni.dango;

import static org.junit.Assert.*;
import java.io.BufferedReader;
import java.io.InputStreamReader;
import java.net.InetAddress;
import java.net.ServerSocket;
import java.net.Socket;
import java.nio.charset.StandardCharsets;
import org.junit.Test;

public class ServerProbeTest {
    private static final class TestServer implements AutoCloseable {
        private final ServerSocket listener;
        TestServer() throws Exception {
            listener = new ServerSocket(0, 8, InetAddress.getByName("127.0.0.1"));
            Thread worker = new Thread(() -> {
                while (!listener.isClosed()) {
                    try (Socket client = listener.accept()) {
                        client.setSoTimeout(2000);
                        BufferedReader input = new BufferedReader(new InputStreamReader(client.getInputStream(), StandardCharsets.US_ASCII));
                        String request = input.readLine();
                        if (request == null) continue;
                        String path = request.split(" ")[1];
                        String body = path.equals("/login.html") ? "<title>Dango</title><form id=\"form-login\"></form>" : "<title>Another app</title>";
                        String status = "200 OK";
                        String extra = "";
                        if (path.startsWith("/loop/")) { status = "302 Found"; extra = "Location: /loop/login.html\r\n"; }
                        if (path.startsWith("/missing/")) status = "404 Not Found";
                        byte[] bytes = body.getBytes(StandardCharsets.UTF_8);
                        String header = "HTTP/1.1 " + status + "\r\n" + extra + "Content-Length: " + bytes.length + "\r\nConnection: close\r\n\r\n";
                        client.getOutputStream().write(header.getBytes(StandardCharsets.US_ASCII));
                        client.getOutputStream().write(bytes);
                    } catch (Exception exception) {
                        if (!listener.isClosed()) throw new RuntimeException(exception);
                    }
                }
            });
            worker.setDaemon(true); worker.start();
        }
        String base() { return "http://127.0.0.1:" + listener.getLocalPort() + "/"; }
        @Override public void close() throws Exception { listener.close(); }
    }
    @Test public void connectsOnlyAfterRecognizingDangoLogin() throws Exception {
        try (TestServer server = new TestServer()) { assertEquals(server.base(), ServerProbe.connect(server.base())); }
    }
    @Test public void rejectsWrongServersAndRedirectLoops() throws Exception {
        try (TestServer server = new TestServer()) {
            for (String path : new String[]{"wrong/", "loop/", "missing/"}) {
                try { ServerProbe.connect(server.base() + path); fail("accepted wrong server: " + path); }
                catch (IllegalArgumentException expected) { }
            }
        }
    }
}
