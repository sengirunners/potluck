// potluck://open?invite=<the invite link, URL-encoded>, which the join page's
// "Open in Potluck" opens. Any web page can open one, so the app only puts
// the invite in the setup window's field: the person presses the button.
// The invite is never logged and never an argument. Plain Foundation, so
// macos/PotluckMenu/test.sh compiles it.

import Foundation

/// The invite link in url, or nil when url is not exactly that: syntax only
/// (the join page's own, site/public/join.js), of either kind, v1 (join) or
/// h1 (host), as kit/project/testdata/invite-links.json pins them; potluck
/// judges the invite (inviteCode only unwraps the code it carries).
func inviteIn(_ url: URL) -> String? {
    guard url.absoluteString.utf8.count <= 2048,
          let c = URLComponents(url: url, resolvingAgainstBaseURL: false),
          c.scheme?.lowercased() == "potluck", c.host?.lowercased() == "open",
          c.path.isEmpty || c.path == "/", c.user == nil, c.password == nil, c.port == nil, c.fragment == nil,
          let items = c.queryItems, items.count == 1, items[0].name == "invite", let invite = items[0].value
    else { return nil }
    return invite.range(of: joinPageLink, options: .regularExpression) == nil ? nil : invite
}

/// The join page's invite link, of either kind: the one shape this app takes.
let joinPageLink = "^https://potluck\\.sh/join#(v1|h1)\\.[A-Za-z0-9_-]{16,600}\\z"

/// What potluck is given for the field's text s: the code inside a link of
/// the join page's shape, else s. Every potluck that reads an invite from
/// stdin takes a code, so one from before a link's kind takes the link too.
/// The kind needs no word from here: the field is only for host, which takes
/// either kind. A link that is not exactly a code inside goes as it is, for
/// potluck to refuse.
func inviteCode(_ s: String) -> String {
    guard s.range(of: joinPageLink, options: .regularExpression) != nil, let frag = s.split(separator: "#").last else { return s }
    var b64 = frag.dropFirst(3).replacingOccurrences(of: "-", with: "+").replacingOccurrences(of: "_", with: "/")
    while b64.count % 4 != 0 { b64 += "=" }
    guard let raw = Data(base64Encoded: b64), let code = String(data: raw, encoding: .utf8), !code.isEmpty, !code.contains("/join"),
          code.unicodeScalars.allSatisfy({ $0.value >= 0x21 && $0.value <= 0x7e }) else { return s }
    return code
}

/// The link that gives another copy of the app the same invite.
func inviteURL(_ invite: String) -> URL? {
    var c = URLComponents()
    c.scheme = "potluck"
    c.host = "open"
    c.queryItems = [URLQueryItem(name: "invite", value: invite)]
    return c.url
}

/// What a link's invite does to the field, which holds text.
enum InviteFill { case fill, ask }

func inviteFill(field: String, invite: String) -> InviteFill {
    let has = field.trimmingCharacters(in: .whitespacesAndNewlines)
    return has.isEmpty || has == invite ? .fill : .ask
}
