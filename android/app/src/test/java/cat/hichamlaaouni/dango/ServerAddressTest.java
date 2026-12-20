package cat.hichamlaaouni.dango;

import static org.junit.Assert.*;
import org.junit.Test;

public class ServerAddressTest {
    @Test public void acceptsServerUrlsAndRemovesPageFragments() {
        assertEquals("https://dango.example.com/", ServerAddress.normalize(" dango.example.com "));
        assertEquals("https://dango.example.com/", ServerAddress.normalize("https://dango.example.com/#library"));
        assertEquals("http://192.168.1.50:8787/", ServerAddress.normalize("http://192.168.1.50:8787"));
        assertEquals("https://example.com/dango/", ServerAddress.normalize("https://example.com/dango/login.html"));
    }
    @Test public void rejectsCredentialsAndNonWebSchemes() {
        for (String value : new String[]{"", "file:///data/data", "javascript://example.com", "https://user:secret@example.com", "https://example.com:70000", "https://example.com:0"}) {
            try { ServerAddress.normalize(value); fail("accepted invalid address: " + value); }
            catch (IllegalArgumentException expected) { }
        }
    }
}
