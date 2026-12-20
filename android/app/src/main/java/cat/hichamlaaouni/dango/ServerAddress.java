package cat.hichamlaaouni.dango;

import java.net.URI;
import java.net.URISyntaxException;
import java.util.Locale;

final class ServerAddress {
    static String normalize(String value) {
        String input = value.trim();
        if (input.isEmpty()) throw new IllegalArgumentException("Enter your Dango server URL.");
        if (!input.contains("://")) input = "https://" + input;
        try {
            URI uri = new URI(input);
            String scheme = uri.getScheme().toLowerCase(Locale.ROOT);
            if ((!scheme.equals("https") && !scheme.equals("http")) || uri.getHost() == null
                    || uri.getRawUserInfo() != null || uri.getPort() == 0 || uri.getPort() > 65535) {
                throw new IllegalArgumentException("Use an HTTP or HTTPS server URL without embedded credentials.");
            }
            String path = uri.getPath();
            if (path == null) path = "";
            path = path.replaceFirst("/(?:index|login|setup)\\.html$", "");
            path = path.replaceAll("/+$", "") + "/";
            return new URI(scheme, null, uri.getHost().toLowerCase(Locale.ROOT), uri.getPort(), path, null, null).toASCIIString();
        } catch (URISyntaxException exception) {
            throw new IllegalArgumentException("Enter a valid server URL.");
        }
    }
}
