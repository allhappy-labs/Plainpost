import XCTest
@testable import PlainpostCore

final class MailQuotePartsTests: XCTestCase {
    func testOwnTextDropsAGermanAttributionAndItsQuote() {
        let body = "Danke, passt.\n\nAm 20.10.2026 um 14:05 schrieb Maria Chen <m@x.example>:\n> Geht Dienstag?"
        XCTAssertEqual(MailQuoteParts.ownText(of: body), "Danke, passt.")
    }

    func testOwnTextOfAPureForwardIsEmpty() {
        XCTAssertEqual(MailQuoteParts.ownText(of: "\(MailQuoteParts.forwardMarker)\nFrom: a@x\nDate: Tue\nTo: b@y\n\nHi"), "")
    }

    func testOwnTextOfABodyWithoutQuotesIsTheWholeBodyTrimmed() {
        XCTAssertEqual(MailQuoteParts.ownText(of: "  Hi Tom,\n\nBest,\nOleh\n"), "Hi Tom,\n\nBest,\nOleh")
    }

    func testABodyWithoutQuotedMailIsAllAuthored() {
        XCTAssertNil(MailQuoteParts.quoteStart(in: "Hello team.\n\nSee you."))
        let parts = MailQuoteParts.split("  Hello team.\n\nSee you.\n")
        XCTAssertEqual(parts.authored, "Hello team.\n\nSee you.")
        XCTAssertNil(parts.quoted)
    }

    func testAForwardedMessageIsQuoted() {
        let body = "fyi see below\n\n---------- Forwarded message ----------\nFrom: Maria <maria@x.example>\n\nSecret plans"
        XCTAssertEqual(MailQuoteParts.quoteStart(in: body), 15)
        let parts = MailQuoteParts.split(body)
        XCTAssertEqual(parts.authored, "fyi see below")
        XCTAssertEqual(parts.quoted, "---------- Forwarded message ----------\nFrom: Maria <maria@x.example>\n\nSecret plans")
    }

    func testAFreshForwardHasNoAuthoredText() {
        let parts = MailQuoteParts.split("\n\n---------- Forwarded message ----------\nFrom: M <m@x.example>")
        XCTAssertEqual(parts.authored, "")
        XCTAssertNotNil(parts.quoted)
    }

    func testAReopenedReplysQuoteIsQuoted() {
        let parts = MailQuoteParts.split("Thanks!\n\nOn Sep 26, Maria Chen wrote:\n> Secret plans\n>\n> More")
        XCTAssertEqual(parts.authored, "Thanks!")
        XCTAssertEqual(parts.quoted, "On Sep 26, Maria Chen wrote:\n> Secret plans\n>\n> More")
    }

    func testWroteWithoutAQuoteUnderItIsTheAuthorsText() {
        XCTAssertNil(MailQuoteParts.quoteStart(in: "Maria wrote:\nthe plan is fine"))
    }

    func testJoiningPutsTheQuoteBackUnderTheText() {
        XCTAssertEqual(MailQuoteParts.joined(authored: "Thank you!", quoted: "On Sep 26, M wrote:\n> x"),
                       "Thank you!\n\nOn Sep 26, M wrote:\n> x")
        XCTAssertEqual(MailQuoteParts.joined(authored: "", quoted: "q"), "q")
        XCTAssertEqual(MailQuoteParts.joined(authored: "Only", quoted: nil), "Only")
    }

    func testARewrittenSelectionKeepsTheSpaceAroundIt() {
        XCTAssertEqual(MailQuoteParts.keepingEdges(of: "\nsee you tuesday\n\n", around: "  See you Tuesday."),
                       "\nSee you Tuesday.\n\n")
        XCTAssertEqual(MailQuoteParts.keepingEdges(of: "team", around: "everyone"), "everyone")
    }

    // MARK: Line endings and other quote shapes (quoted mail must never be sent)

    func testCRLFAndCRBodiesSplitLikeLFOnes() {
        let forward = "fyi\r\n\r\n---------- Forwarded message ----------\r\nFrom: M <m@x.example>\r\n\r\nSecret"
        XCTAssertEqual(MailQuoteParts.quoteStart(in: forward), 7)
        XCTAssertEqual(MailQuoteParts.split(forward).authored, "fyi")
        XCTAssertEqual(MailQuoteParts.split(forward).quoted?.hasPrefix("---------- Forwarded"), true)

        let reply = "Thanks!\r\n\r\nOn Sep 26, Maria wrote:\r\n> Secret\r\n> More"
        XCTAssertEqual(MailQuoteParts.quoteStart(in: reply), 11)
        XCTAssertEqual(MailQuoteParts.split(reply).authored, "Thanks!")
        XCTAssertEqual(MailQuoteParts.split(reply).quoted, "On Sep 26, Maria wrote:\r\n> Secret\r\n> More")

        let oldMac = "Thanks!\r\rOn Sep 26, Maria wrote:\r> Secret"
        XCTAssertEqual(MailQuoteParts.split(oldMac).authored, "Thanks!")
        XCTAssertEqual(MailQuoteParts.split(oldMac).quoted, "On Sep 26, Maria wrote:\r> Secret")
    }

    func testOffsetsCountUTF16UnitsEvenAfterEmoji() {
        XCTAssertEqual(MailQuoteParts.quoteStart(in: "👋 hi\n\nOn Sep 26, M wrote:\n> x"), 7)
    }

    func testAWrappedAttributionStartsAtItsFirstLine() {
        let body = "Thanks!\n\nOn Fri, Sep 26, 2026 at 9:00 AM, Maria Chen <maria@x.example>\nwrote:\n> Secret"
        let parts = MailQuoteParts.split(body)
        XCTAssertEqual(parts.authored, "Thanks!")
        XCTAssertEqual(parts.quoted, "On Fri, Sep 26, 2026 at 9:00 AM, Maria Chen <maria@x.example>\nwrote:\n> Secret")
    }

    func testAWrappedAttributionDoesNotSwallowTheLineAboveIt() {
        let parts = MailQuoteParts.split("Thanks!\nOn Sep 26, Maria <m@x.example>\nwrote:\n> Secret")
        XCTAssertEqual(parts.authored, "Thanks!")
        XCTAssertTrue(parts.quoted?.hasPrefix("On Sep 26") == true)
        let other = MailQuoteParts.split("Line one\nMaria Chen wrote:\n> Secret")
        XCTAssertEqual(other.authored, "Line one")
        XCTAssertEqual(other.quoted, "Maria Chen wrote:\n> Secret")
    }

    func testOutlookOriginalMessageIsQuoted() {
        let body = "Sounds good.\n\n-----Original Message-----\nFrom: Maria\nSent: Friday\n\nSecret"
        let parts = MailQuoteParts.split(body)
        XCTAssertEqual(parts.authored, "Sounds good.")
        XCTAssertEqual(parts.quoted, "-----Original Message-----\nFrom: Maria\nSent: Friday\n\nSecret")
    }

    func testAHeaderBlockWithoutAMarkerIsQuoted() {
        let body = "Sounds good.\n\nFrom: Maria Chen <maria@x.example>\nSent: Friday, September 26, 2026 9:00 AM\nTo: Me <me@x.example>\nSubject: Plans\n\nSecret"
        let parts = MailQuoteParts.split(body)
        XCTAssertEqual(parts.authored, "Sounds good.")
        XCTAssertTrue(parts.quoted?.hasPrefix("From: Maria Chen") == true)

        let dated = MailQuoteParts.split("Hi\n\nFrom: M\nDate: Fri\nSubject: Plans\n\nSecret")
        XCTAssertEqual(dated.authored, "Hi")
    }

    func testAFromLineWithoutTheRestOfAHeaderBlockIsTheAuthorsText() {
        XCTAssertNil(MailQuoteParts.quoteStart(in: "From: the team,\nplease review the plan."))
        XCTAssertNil(MailQuoteParts.quoteStart(in: "From: Maria\nTo: you\n"))
    }

    func testABlankLineBetweenWroteAndTheQuoteStillQuotes() {
        let parts = MailQuoteParts.split("Thanks!\n\nOn Sep 26, Maria wrote:\n\n> Secret")
        XCTAssertEqual(parts.authored, "Thanks!")
        XCTAssertEqual(parts.quoted, "On Sep 26, Maria wrote:\n\n> Secret")
    }

    func testABodyThatOpensWithQuotedLinesIsQuoted() {
        let parts = MailQuoteParts.split("\n> Secret\n> More\n\nMy answer")
        XCTAssertEqual(parts.authored, "")
        XCTAssertEqual(parts.quoted, "> Secret\n> More\n\nMy answer")
        XCTAssertNil(MailQuoteParts.quoteStart(in: "My answer\n> a markdown quote I wrote"))
    }

    func testSplitThenJoinedIsLosslessForQuotedUnquotedAndEmptyAuthoredBodies() {
        let bodies = [
            "Thanks!\n\nOn Sep 26, Maria wrote:\n> Secret",
            "Hello team.\n\nSee you.",
            "---------- Forwarded message ----------\nFrom: M <m@x.example>\n\nSecret",
            "On Sep 26, Maria wrote:\n> Secret",
            "fyi\n\n-----Original Message-----\nFrom: M\nSent: Fri\nTo: me\nSecret",
            "",
        ]
        for body in bodies {
            let parts = MailQuoteParts.split(body)
            XCTAssertEqual(MailQuoteParts.joined(authored: parts.authored, quoted: parts.quoted), body, body)
        }
    }

    // MARK: Quoted mail in other languages (the author writes more than English)

    /// `authored` above `quoted` must split exactly there, and joining must give the body back.
    private func assertSplits(_ authored: String, from quoted: String, file: StaticString = #filePath, line: UInt = #line) {
        let body = authored + "\n\n" + quoted
        let parts = MailQuoteParts.split(body)
        XCTAssertEqual(parts.authored, authored, file: file, line: line)
        XCTAssertEqual(parts.quoted, quoted, file: file, line: line)
        XCTAssertEqual(MailQuoteParts.joined(authored: parts.authored, quoted: parts.quoted), body, file: file, line: line)
    }

    func testGermanAttributionsAndMarkersAreQuoted() {
        assertSplits("Danke!", from: "Am 26.09.2026 um 09:00 schrieb Maria Chen <maria@x.example>:\n> Geheim")
        assertSplits("Danke!", from: "Maria Chen <maria@x.example> schrieb am Fr., 26. Sept. 2026 um 09:00:\n\n> Geheim")
        assertSplits("Danke!", from: "AM 26.09.2026 UM 09:00 SCHRIEB MARIA CHEN:\n> Geheim")
        assertSplits("Danke!", from: "Am 26.09.2026 um 09:00 schrieb Maria Chen\n<maria@x.example>:\n> Geheim")
        assertSplits("Siehe unten", from: "---------- Weitergeleitete Nachricht ----------\nVon: Maria\nDatum: Fr\nBetreff: Plan\n\nGeheim")
        assertSplits("Ok", from: "-----Ursprüngliche Nachricht-----\nVon: Maria\nGesendet: Freitag\nAn: mich\n\nGeheim")
        assertSplits("Ok", from: "Von: Maria Chen <maria@x.example>\nGesendet: Freitag, 26. September 2026 09:00\nAn: Ich\nBetreff: Plan\n\nGeheim")
        assertSplits("Siehe unten", from: "Anfang der weitergeleiteten Nachricht:\n\nVon: Maria\nDatum: Fr\nBetreff: Plan\n\nGeheim")
    }

    func testFrenchAttributionsAndMarkersAreQuoted() {
        assertSplits("Merci !", from: "Le 26 sept. 2026 à 09:00, Maria Chen <maria@x.example> a écrit :\n> Secret")
        assertSplits("Merci !", from: "Le ven. 26 sept. 2026 à 09:00, Maria Chen <maria@x.example>\na écrit\u{00A0}:\n> Secret")
        assertSplits("Voir ci-dessous", from: "---------- Message transféré ----------\nDe : Maria\nDate : ven.\nObjet : Plan\n\nSecret")
        assertSplits("Ok", from: "-------- Message d'origine --------\nDe : Maria\n\nSecret")
        assertSplits("Ok", from: "De : Maria Chen\nEnvoyé : vendredi 26 septembre 2026 09:00\nÀ : Moi\nObjet : Plan\n\nSecret")
        assertSplits("Voir ci-dessous", from: "Début du message réexpédié :\n\nDe : Maria\nDate : ven.\nObjet : Plan\n\nSecret")
    }

    func testSpanishAttributionsAndMarkersAreQuoted() {
        assertSplits("Gracias", from: "El vie, 26 sept 2026 a las 9:00, Maria Chen (<maria@x.example>) escribió:\n> Secreto")
        assertSplits("Gracias", from: "El 26/09/2026 a las 9:00, Maria escribio:\n> Secreto")
        assertSplits("Mira abajo", from: "---------- Mensaje reenviado ----------\nDe: Maria\nFecha: vie\nAsunto: Plan\n\nSecreto")
        assertSplits("Ok", from: "-----Mensaje original-----\nDe: Maria\nEnviado: viernes\nPara: mí\n\nSecreto")
        assertSplits("Mira abajo", from: "Inicio del mensaje reenviado:\n\nDe: Maria\nFecha: vie\nAsunto: Plan\n\nSecreto")
    }

    func testItalianAttributionsAndMarkersAreQuoted() {
        assertSplits("Grazie", from: "Il giorno ven 26 set 2026 alle ore 09:00 Maria Chen <maria@x.example> ha scritto:\n> Segreto")
        assertSplits("Vedi sotto", from: "---------- Messaggio inoltrato ----------\nDa: Maria\nData: ven\nOggetto: Piano\n\nSegreto")
        assertSplits("Ok", from: "-----Messaggio originale-----\nDa: Maria\nInviato: venerdì\nA: me\n\nSegreto")
        assertSplits("Vedi sotto", from: "Inizio messaggio inoltrato:\n\nDa: Maria\nData: ven\nOggetto: Piano\n\nSegreto")
    }

    func testDutchAttributionsAndMarkersAreQuoted() {
        assertSplits("Bedankt", from: "Op vr 26 sep 2026 om 09:00 schreef Maria Chen <maria@x.example>:\n> Geheim")
        assertSplits("Zie onder", from: "---------- Doorgestuurd bericht ----------\nVan: Maria\nDatum: vr\nOnderwerp: Plan\n\nGeheim")
        assertSplits("Ok", from: "-----Oorspronkelijk bericht-----\nVan: Maria\nVerzonden: vrijdag\nAan: mij\n\nGeheim")
        assertSplits("Zie onder", from: "Begin doorgestuurd bericht:\n\nVan: Maria\nDatum: vr\nOnderwerp: Plan\n\nGeheim")
    }

    func testPolishAttributionsAndMarkersAreQuoted() {
        assertSplits("Dzięki", from: "W dniu pt., 26 wrz 2026 o 09:00 Maria Chen <maria@x.example> napisał(a):\n> Tajne")
        assertSplits("Dzięki", from: "Dnia 26.09.2026 o 09:00 Maria napisała:\n> Tajne")
        assertSplits("Zobacz niżej", from: "---------- Przekazana wiadomość ----------\nOd: Maria\nData: pt.\nTemat: Plan\n\nTajne")
        assertSplits("Ok", from: "-----Oryginalna wiadomość-----\nOd: Maria\nWysłano: piątek\nDo: ja\n\nTajne")
        assertSplits("Zobacz niżej", from: "Początek przekazanej wiadomości:\n\nOd: Maria\nData: pt.\nTemat: Plan\n\nTajne")
    }

    func testUkrainianAttributionsAndMarkersAreQuoted() {
        assertSplits("Дякую", from: "пт, 26 вер. 2026 р. о 09:00 Maria Chen <maria@x.example> пише:\n> Секрет")
        assertSplits("Дякую", from: "У пт, 26 вер. 2026 р. о 09:00 Maria Chen <maria@x.example> написав(ла):\n> Секрет")
        assertSplits("Дивись нижче", from: "---------- Переслане повідомлення ----------\nВід: Maria\nДата: пт\nТема: План\n\nСекрет")
        assertSplits("Ок", from: "-----Вихідне повідомлення-----\nВід: Maria\nВідправлено: п'ятниця\nКому: мені\n\nСекрет")
        assertSplits("Дивись нижче", from: "Початок пересланого повідомлення:\n\nВід: Maria\nДата: пт\nТема: План\n\nСекрет")
    }

    func testRussianAttributionsAndMarkersAreQuoted() {
        assertSplits("Спасибо", from: "пт, 26 сент. 2026 г. в 09:00, Maria Chen <maria@x.example> писал(а):\n> Секрет")
        assertSplits("Спасибо", from: "26.09.2026, 09:00, Maria написала:\n> Секрет")
        assertSplits("Смотри ниже", from: "---------- Пересылаемое сообщение ----------\nОт: Maria\nДата: пт\nТема: План\n\nСекрет")
        assertSplits("Ок", from: "-----Исходное сообщение-----\nОт: Maria\nОтправлено: пятница\nКому: мне\n\nСекрет")
        assertSplits("Смотри ниже", from: "Начало пересланного сообщения:\n\nОт: Maria\nДата: пт\nТема: План\n\nСекрет")
    }

    func testLocalizedLookalikesWithoutAQuoteOrHeaderBlockAreTheAuthorsText() {
        let prose = [
            "Maria schrieb:\ndas ist der Plan",
            "Maria schrieb mir gestern:\n\nDanke für den Plan.",
            "Le 26 sept. Maria a écrit :\nje suis d'accord",
            "Maria escribió:\nestoy de acuerdo",
            "Maria ha scritto:\nsono d'accordo",
            "Maria schreef:\nik ben het eens",
            "Maria napisała:\nzgadzam się",
            "Maria пише:\nя згодна",
            "Maria писала:\nя согласна",
            "Am Montag schrieb Maria einen langen Brief, ohne Doppelpunkt",
            "Von: dem Team,\nbitte den Plan prüfen.",
            "Von: Maria\nAn: dich\n",
            "Anfang der weitergeleiteten Nachricht:\nbitte lesen",
            "Das Original-Nachricht-Konzept ist neu.",
        ]
        for text in prose {
            XCTAssertNil(MailQuoteParts.quoteStart(in: text), text)
        }
    }

    func testOutlookHeaderBlocksAreQuotedInEveryLanguageWithSentOrDateLabels() {
        // (from, sent, date, to, subject) as Outlook writes them, one shape per label.
        let labels = [
            ("Von", "Gesendet", "Datum", "An", "Betreff"),
            ("De", "Envoyé", "Date", "À", "Objet"),
            ("De", "Enviado el", "Fecha", "Para", "Asunto"),
            ("Da", "Inviato", "Data", "A", "Oggetto"),
            ("Van", "Verzonden", "Datum", "Aan", "Onderwerp"),
            ("Od", "Wysłano", "Data", "Do", "Temat"),
            ("Від", "Надіслано", "Дата", "Кому", "Тема"),
            ("От", "Отправлено", "Дата", "Кому", "Тема"),
        ]
        for (from, sent, date, to, subject) in labels {
            for when in [sent, date] {
                let header = "\(from): Maria Chen <maria@x.example>\n\(when): 26 2026 09:00\n\(to): Me <me@x.example>\n\(subject): Plan\n\nSecret"
                assertSplits("Ok", from: header)
            }
        }
        // French puts a no-break space before the colon.
        assertSplits("Ok", from: "De\u{00A0}: Maria\nEnvoyé\u{00A0}: vendredi\nÀ\u{00A0}: Moi\nObjet\u{00A0}: Plan\n\nSecret")
        // Spanish Outlook, in full.
        assertSplits("Gracias", from: "De: Maria Chen <maria@x.example>\nEnviado el: viernes, 26 de septiembre de 2026 9:00\nPara: Yo\nAsunto: Plan\n\nSecreto")
    }

    func testAnAuthorSentenceAboveAnAttributionStaysAuthored() {
        let french = MailQuoteParts.split("Le projet avance bien.\nLe 26 sept. 2026 à 09:00, Maria <maria@x.example> a écrit :\n> Secret")
        XCTAssertEqual(french.authored, "Le projet avance bien.")
        XCTAssertEqual(french.quoted, "Le 26 sept. 2026 à 09:00, Maria <maria@x.example> a écrit :\n> Secret")

        let wrapped = MailQuoteParts.split("Le projet avance bien.\nMaria Chen <maria@x.example>\na écrit :\n> Secret")
        XCTAssertEqual(wrapped.authored, "Le projet avance bien.")
        XCTAssertEqual(wrapped.quoted, "Maria Chen <maria@x.example>\na écrit :\n> Secret")

        let russian = MailQuoteParts.split("В целом всё хорошо.\nпт, 26 сент. 2026 г. в 09:00, Maria <maria@x.example> писал(а):\n> Секрет")
        XCTAssertEqual(russian.authored, "В целом всё хорошо.")
        XCTAssertEqual(russian.quoted, "пт, 26 сент. 2026 г. в 09:00, Maria <maria@x.example> писал(а):\n> Секрет")

        let german = MailQuoteParts.split("Am Montag passt es mir.\nAm 26.09.2026 um 09:00 schrieb Maria Chen\n<maria@x.example>:\n> Geheim")
        XCTAssertEqual(german.authored, "Am Montag passt es mir.")
        XCTAssertTrue(german.quoted?.hasPrefix("Am 26.09.2026") == true)
    }

    func testASentenceThatMerelyContainsTheVerbIsNotAnAttribution() {
        let parts = MailQuoteParts.split("As I wrote earlier, here is the quote:\n> Secret plans")
        XCTAssertEqual(parts.authored, "As I wrote earlier, here is the quote:", "the author's sentence is not quoted mail")
        XCTAssertEqual(parts.quoted, "> Secret plans", "only the quote under it is")
        let russian = MailQuoteParts.split("Как я писал раньше, вот цитата:\n> Секрет")
        XCTAssertEqual(russian.authored, "Как я писал раньше, вот цитата:")
        XCTAssertEqual(russian.quoted, "> Секрет")
        let french = MailQuoteParts.split("Comme Maria a écrit hier, voici la citation :\n> Secret")
        XCTAssertEqual(french.authored, "Comme Maria a écrit hier, voici la citation :")
        XCTAssertEqual(french.quoted, "> Secret")
    }

    func testUppercaseCyrillicAttributionsAreQuoted() {
        assertSplits("Спасибо", from: "ПТ, 26 СЕНТ. 2026 Г. В 09:00, MARIA CHEN <MARIA@X.EXAMPLE> ПИСАЛ(А):\n> СЕКРЕТ")
        assertSplits("Дякую", from: "ПТ, 26 ВЕР. 2026 Р. О 09:00 MARIA CHEN <MARIA@X.EXAMPLE> НАПИСАВ(ЛА):\n> СЕКРЕТ")
    }
}
