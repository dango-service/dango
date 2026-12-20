package cat.hichamlaaouni.dango;

import java.io.ByteArrayOutputStream;
import java.io.InputStream;
import java.net.HttpURLConnection;
import java.net.URI;
import java.nio.charset.StandardCharsets;

final class ServerProbe {
    static String connect(String base) throws Exception {
        URI target = URI.create(base).resolve("login.html");
        for (int attempt = 0; attempt < 5; attempt++) {
            HttpURLConnection connection = (HttpURLConnection) target.toURL().openConnection();
            connection.setConnectTimeout(8000);
            connection.setReadTimeout(8000);
            connection.setInstanceFollowRedirects(false);
            connection.setRequestProperty("Accept", "text/html");
            try {
                int status = connection.getResponseCode();
                if (status >= 300 && status < 400) {
                    String location = connection.getHeaderField("Location");
                    if (location == null) throw new IllegalArgumentException("The server returned an invalid redirect.");
                    URI next = target.resolve(location);
                    if ("https".equalsIgnoreCase(target.getScheme()) && "http".equalsIgnoreCase(next.getScheme())) {
                        throw new IllegalArgumentException("The server redirected to an insecure connection.");
                    }
                    ServerAddress.normalize(next.toString());
                    target = next;
                    continue;
                }
                if (status != 200) throw new IllegalArgumentException("The server returned HTTP " + status + ".");
                try (InputStream input = connection.getInputStream(); ByteArrayOutputStream body = new ByteArrayOutputStream()) {
                    byte[] buffer = new byte[4096];
                    int count;
                    while ((count = input.read(buffer)) != -1) {
                        body.write(buffer, 0, count);
                        if (body.size() > 131072) throw new IllegalArgumentException("The server did not return a Dango login page.");
                    }
                    String html = body.toString(StandardCharsets.UTF_8.name());
                    if (!html.toLowerCase(java.util.Locale.ROOT).contains("dango") || !html.contains("form-login")) {
                        throw new IllegalArgumentException("This URL does not point to a Dango server.");
                    }
                }
                return ServerAddress.normalize(target.toString());
            } finally {
                connection.disconnect();
            }
        }
        throw new IllegalArgumentException("The server redirected too many times.");
    }
}
