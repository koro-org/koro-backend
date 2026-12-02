package ingest

import "strings"

// The word lists of the name mask (mask.go, BE-219, T-434). Every entry is
// written in Turkish lower case and looked up by nameKey (case and the
// Turkish letters folded: "İSMAİL", "Ismail" and "ismail" are one key).
// The lists are a heuristic's, not a register of people: a name of a list
// is masked only in the shapes mask.go describes.

// wordSet is a set of nameKey keys.
type wordSet map[string]bool

func newWordSet(lists ...string) wordSet {
	s := wordSet{}
	for _, l := range lists {
		for _, w := range strings.Fields(l) {
			s[nameKey(w)] = true
		}
	}
	return s
}

// firstNames are given names that are hardly ever anything else: one alone
// is a person ("Zeynep'in konseri"), one before a capitalised word is a
// person and a surname ("Ahmet Örnek").
var firstNames = newWordSet(
	// Turkish, male.
	`ahmet mehmet mustafa ali hüseyin hasan ibrahim ismail osman yusuf murat ömer halil süleyman abdullah mahmut
	salih emre hakan adem serkan burak yunus orhan kemal bülent erkan volkan serdar tolga gökhan sinan
	oğuz okan tuncay engin alper berk berkay emir enes eren furkan kaan kerem arda baran batuhan buğra cihan çağatay
	çağlar doğukan efe emirhan ertuğrul ferhat fikret gökay gürkan harun ilker irfan kağan kenan koray kutay
	melih metin mithat muhammed muhammet necati nevzat oktay orçun rıza sabri sadık selim semih sercan sezgin şükrü
	taner tarık taylan tayfun timur tuğrul tunahan turgut ünal utku vedat yasin yiğit yücel zeki ziya abdulkadir
	abdurrahman alparslan anıl atakan aykut aytaç bahadır bekir berkan cemal cengiz cüneyt ercan erdal erhan
	ersin ertan erol faruk ferit fuat güray hamza hayati hikmet hilmi hüsnü ilhan ilyas kamil kazım kubilay lütfi
	mazhar mehmetcan metehan mücahit namık nazım nihat nuri nurettin oğuzhan onat orkun özkan rauf reşat rüştü
	sami samet seçkin selahattin sertaç şenol şevket talha tamer tevfik yakup yalçın yaşar yener zekeriya caner
	cenk erdinç gökalp göktuğ hakkı ilkay ilkan kerim mesut muzaffer necdet nedim nejat nusret orhun rahmi sedat
	serhat sertan soner şener tahsin taha tolunay uğurcan umutcan yekta yiğitcan zihni atilla attila berat bilal
	burhan coşkun dursun ekrem enver erkut eşref feyzi gürsel hacı hami haydar ilhami ismet kadri kamuran lokman
	mahir mecit mehdi mesud metehan muammer muhsin mümin naci nadir necip nevfel niyazi nuh numan oğulcan
	recai rasim refik remzi rıdvan sabahattin saffet sait semi sırrı suat şahap şakir şemsettin şeref
	tacettin talat tayyip teoman tunca vahit veysel yahya yaşar yücel zülfikar`,
	// Turkish, female.
	`ayşe fatma emine hatice zeynep elif meryem şerife zehra merve esra büşra ayten hülya sevim leyla tuğba seda
	ayşegül canan cansu ceren didem eda feride gülay gülsüm gülşen hande ilknur irem kübra melike melis nazlı nesrin
	nihan nilay rukiye sanem selin selma semra serpil sevil sibel songül şeyma tülay tuğçe ümran yeliz zerrin
	zübeyde aleyna aylin aynur ayşenur bengü berna betül beyza cansel ecem elçin elvan esma feyza figen gökçe güler
	gülizar gülten gülnur hacer handan havva ışıl jale kevser lerzan melda meral münevver müge nazan nermin neslihan
	nevin nilgün nurcan nuray özden perihan rabia saadet sabiha sadiye safiye selda selen sena sinem şule tuba
	tülin türkan yeter zeliha zuhal ahsen almila ayça azra beril berfin ceyda dila elanur esila eslem fadime
	gülçin helin ilayda iclal mihriban miray nazife nisa nursena rümeysa sude süeda sümeyye tuana zümra gülsen
	hümeyra nida ayfer aysel aysun belgin birsen cemile dilara dilek döndü dudu emel esengül fehime fikriye gönül
	gülbahar gülcan gülden gülhan güllü güner hafize halime hamide hayriye hediye huriye hüsniye kadriye kamile
	keriman lütfiye makbule mediha melahat meliha mualla mukaddes müberra münire müzeyyen naciye nadide nagihan
	nazmiye necla nefise nesibe nezihe nihal nurdan nurgül nurten nurhan pakize rahime remziye saliha semiha
	serife sevgül sevtap şengül şükriye tülin ülfet vildan zahide zekiye zerrin zühal`,
	// International.
	`john james robert michael william david richard joseph thomas charles christopher daniel matthew anthony
	donald steven paul andrew joshua kenneth kevin brian george edward ronald timothy jason jeffrey ryan jacob gary
	nicholas eric jonathan stephen larry justin scott brandon benjamin samuel gregory alexander raymond patrick
	dennis jerry tyler aaron henry nathan douglas zachary peter kyle walter ethan jeremy harold keith roger noah
	gerald carl terry sean arthur lawrence jesse dylan bryan joe billy bruce albert willie gabriel logan alan wayne
	roy ralph randy eugene vincent russell elijah louis bobby philip johnny mary patricia jennifer linda elizabeth
	barbara susan jessica sarah karen nancy lisa betty margaret sandra ashley kimberly emily donna michelle dorothy
	carol amanda melissa deborah stephanie rebecca sharon laura cynthia kathleen amy shirley angela helen anna
	brenda pamela nicole emma samantha katherine christine debra rachel catherine carolyn janet ruth maria heather
	diane julie joyce olivia kelly christina lauren joan evelyn judith megan cheryl andrea hannah martha jacqueline
	frances gloria teresa kathryn sara janice jean alice madison doris abigail julia judy denise marilyn beverly
	danielle theresa sophia marie diana brittany natalie isabella hans klaus jürgen wolfgang stefan andreas markus
	pierre jacques françois marco giuseppe luca giovanni antonio carlos miguel pablo javier diego ivan dmitri sergei
	vladimir olga natasha elena hiroshi takeshi kenji satoshi akira haruki yuko yoko keiko muhammad ahmad
	mohammed mohamed omar fatima aisha`,
)

// ambiguousNames are given names that are also common words, places or
// days ("Deniz", "Barış", "Bahar"): masked only before a known surname
// ("Deniz Örnekoğlu", "Barış Yılmaz") or by a cue, never alone.
var ambiguousNames = newWordSet(`deniz can barış umut ekin derya gizem melek aslı duygu ece esin ezgi gaye hilal
	kader lale mine nehir nur pınar sema serap sevda sevgi yağmur yasemin ebru gamze özlem burcu cemre doğa toprak
	ateş güneş bulut onur erdem mert uğur ufuk zafer savaş tufan doruk egemen yalın tunç sarp polat şahin doğan
	yavuz sultan ilke ipek ülkü öykü yaprak şirin naz maya çağla irmak damla defne gonca gül meltem mehtap seher
	sevinç şebnem simge bilge başak hazal ela ayla cem kutlu fatih ramazan bayram recep şaban muharrem mevlüt
	kurtuluş ümit tuna asya ege fırat dicle reyhan nilüfer pelin funda alev ilkim umay ay su ozan selçuk emin
	kadir nail eyüp levent yıldız`)

// surnames are frequent Turkish family names: an ambiguous given name before
// one is a person. A word ending in "oğlu" is a surname as well.
var surnames = newWordSet(`yılmaz kaya demir şahin çelik yıldız yıldırım öztürk aydın özdemir arslan doğan kılıç
	aslan çetin kara koç kurt özkan şimşek polat özcan korkmaz çakır erdoğan yavuz can acar şen aktaş güler yalçın
	güneş bozkurt bulut keskin ünal turan gül özer ışık kaplan avcı sarı tekin taş köse yüksel ateş aksoy karataş
	akın tunç demirci uçar kahraman özbek aktürk sevim erol akbulut akgül baş ekinci tuncer altun altın çiftçi
	coşkun duman er eren erdem genç gündoğdu gür güven kalkan karaca kılınç kocaman korkut metin oral orhan özgür
	özkaya öz sağlam sezer şeker taşkın temiz toprak tosun turgut türkmen uysal ülker yaman yazıcı yiğit yurt
	yücel zengin `)

// publicFigures are the people whose name is the name of a day, a place
// and an institution all over Turkey: never masked (a "10 Kasım Atatürk'ü
// Anma" programme is not personal data).
var publicFigures = map[string]bool{"ataturk": true, "mustafa kemal": true, "mustafa kemal ataturk": true,
	"gazi mustafa kemal": true}

// placeWords are the words of an institution or a place: a name before one
// in the same run of capitalised words names the place, not a person
// ("Mehmet Akif Ersoy Üniversitesi", "Cemil Örnek Konferans Salonu").
var placeWords = newWordSet(`üniversite üniversitesi university kulüp kulübü club topluluk topluluğu fakülte
	fakültesi bölüm bölümü enstitü enstitüsü institute merkez merkezi center centre salon salonu hall amfi amfisi
	amfiteatr amfitiyatro oditoryum oditoryumu auditorium kampüs kampüsü campus yerleşke yerleşkesi bina binası
	building kütüphane kütüphanesi library lise lisesi okul okulu school kolej koleji college vakıf vakfı
	foundation dernek derneği society federasyon federasyonu bakanlık bakanlığı belediye belediyesi müze müzesi
	museum park parkı stadyum stadyumu stadium sahne sahnesi tiyatro tiyatrosu cadde caddesi cad sokak sokağı sk
	bulvar bulvarı mahalle mahallesi mah meydan meydanı köprü köprüsü cami camii hastane hastanesi holding şirket
	şirketi ltd şti ödül ödülü ödülleri award burs bursu kupa kupası cup laboratuvar laboratuvarı lab akademi
	akademisi academy konservatuvar konservatuvarı yurt yurdu kafe cafe restoran otel oteli hotel galeri galerisi
	gallery stüdyo stüdyosu studio rektörlük rektörlüğü dekanlık dekanlığı müdürlük müdürlüğü ofis ofisi birim
	birimi koro korosu orkestra orkestrası ensemble topluluğumuz kulübümüz takım takımı team bahçe bahçesi orman
	ormanı koru korusu çarşı çarşısı lokanta lokantası kongre`)

// eventWords are the words of an event's name: they end a name ("Ahmet
// Örnek Konseri") and are never a surname.
var eventWords = newWordSet(`konser konseri söyleşi söyleşisi söyleşileri dinleti dinletisi resital resitali sergi
	sergisi gösteri gösterisi gösterim gösterimi seminer semineri atölye atölyesi workshop eğitim eğitimi panel
	paneli konferans konferansı zirve zirvesi kongresi sempozyum sempozyumu çalıştay çalıştayı festival festivali
	şenlik şenliği şenlikleri gün günü günleri hafta haftası gece gecesi akşam akşamı parti partisi buluşma
	buluşması tanışma tanışması kamp kampı turnuva turnuvası yarışma yarışması maraton maratonu kurs kursu
	program programı tören töreni gala galası gezi gezisi tur turu talk concert show night day fest meetup summit
	tournament webinar webinarı sunum sunumu oyun oyunu okuma okumaları imza anma anması performans performansı
	ders dersi sınav sınavı toplantı toplantısı oturum oturumu koşu koşusu yürüyüş yürüyüşü kahvaltı kahvaltısı
	yemek yemeği iftar iftarı kermes kermesi maç maçı lig ligi bayram bayramı balo balosu tiyatrosu film filmi
	müzikal müzikali seminar conference lecture exhibition screening party festivali söyleşimiz etkinlik etkinliği
	etkinlikleri event events`)

// performanceWords are the event words that follow a performer's name
// ("Örnek Kişioğlu Konseri"): a title with one after two name-like words
// waits for review (titleNamesPerson).
var performanceWords = newWordSet(`konser konseri resital resitali dinleti dinletisi söyleşi söyleşisi sergi sergisi
	gösteri gösterisi performans performansı imza stand-up standup show concert recital talk live`)

// commonWords are capitalised words of headings and titles that are never
// a name or a surname: months, days, topics, genres and frequent heading
// words.
var commonWords = newWordSet(`ocak şubat mart nisan mayıs haziran temmuz ağustos eylül ekim kasım aralık
	pazartesi salı çarşamba perşembe cuma cumartesi pazar january february march april may june july august
	september october november december monday tuesday wednesday thursday friday saturday sunday
	yeni büyük küçük genç türk türkiye türkiyenin istanbul ankara izmir çanakkale cumhuriyet bahar güz kış yaz
	sonbahar ilkbahar yılbaşı yıl dönem mezuniyet açılış kapanış kariyer bilim teknoloji sanat sanatlar müzik
	müziği halk klasik caz jazz rock pop dans tiyatro sinema fotoğraf resim heykel şiir edebiyat kitap yapay zeka
	zekâ veri bilimi siber güvenlik girişimcilik liderlik online çevrimiçi ücretsiz kayıt başvuru duyuru
	duyurular haber haberler hoş geldin hoşgeldin final ulusal uluslararası geleneksel akustik canlı saat yer
	tarih konum adres detay detaylar bilgi iletişim ana sayfa anasayfa hakkımızda galeri ekip ekibimiz yönetim
	kurulu üyelik modern oda senfoni gitar piyano keman ney bağlama türkü arabesk opera bale halay folklor
	satranç aikido karate judo tekvando yoga pilates fitness futbol basketbol voleybol tenis yüzme yelken dağcılık
	kampçılık çevre gönüllü gönüllülük sosyal kültür kültürel spor sporları sağlık psikoloji hukuk tıp
	mühendislik mimarlık ekonomi işletme matematik fizik kimya biyoloji tarih felsefe sosyoloji edebiyatı dil
	dili ingilizce türkçe almanca fransızca japonca erasmus öğrenci öğrenciler öğrencileri mezun mezunlar
	akademik bilimsel teknik dijital inovasyon tasarım tasarımı robotik yazılım donanım oyun oyunları animasyon
	karikatür çizgi roman kısa uzun belgesel korku komedi drama bilimkurgu fantastik doğal tarihi antik osmanlı
	selçuklu anadolu avrupa asya afrika amerika dünya dünyası evren uzay astronomi gökyüzü denizi kara
	hava orman doğası hayat yaşam gelecek geleceği geçmiş bugün yarın dün sabah öğle öğlen gece
	akşam hafta sonu haftasonu kutlama kutlaması kutlu özel ilk son birinci ikinci üçüncü dördüncü beşinci
	altıncı yedinci sekizinci dokuzuncu onuncu geleneksel klasikleri ulusal bölgesel yerel global küresel
	international national world new old grand big great young open free live annual first second third
	şehit şehitler şehitleri şehitlerimiz şehitlerimizi şehitlerini gazi gaziler zafer zaferi kurtuluş
	bağımsızlık egemenlik özgürlük kadın kadınlar erkek çocuk çocuklar gençlik gençler
	hayvan hayvanlar kedi köpek tanışalım tanışıyoruz merhaba hoşça kal kuzey güney doğu batı kıbrıs grup
	grubu grubumuz`)

// commonPrefixes are word roots whose every form is a common word
// ("Şehitlerimizi", "Öğrencilerimiz").
var commonPrefixes = []string{"sehit", "ogrenci", "katilimci", "gonullu", "universite", "etkinli", "kulub",
	"toplulug"}

// rolePrefixes are the roles written before a person ("eğitmen Örnek
// Kişi", "Konuğumuz Örnek Kişi"), matched as a prefix of nameKey: every
// form of the role ("eğitmenimiz", "konuğumuz") is a role too.
var rolePrefixes = []string{"egitmen", "antrenor", "hoca", "ogretmen", "sanatci", "yazar", "sair", "yonetmen",
	"oyuncu", "konusmaci", "konuk", "konug", "misafir", "moderator", "solist", "kurucu", "danisman", "sensei",
	"shihan", "maestro", "speaker", "guest", "instructor", "trainer", "featuring", "uyesi", "gorevlisi",
	"asistani", "arastirmaci", "diyetisyen", "psikolog", "hakem", "kaptan", "baskan", "koordinator", "temsilci"}

// roleExact are the roles matched whole (as a prefix they would match too
// much: "Ustalık", "Liderlik", "Uzmanlık"), weakRoles among them.
var roleExact = newWordSet(`koç koçu koçumuz şef şefi şefimiz usta ustası ustamız lider lideri liderimiz uzman
	uzmanı uzmanımız doktor doktoru doktorumuz mühendis mühendisi mühendisimiz avukat avukatı sunucu sunucumuz
	sunucusu rehber rehberi rehberimiz mentor mentoru mentorumuz dj mc ft feat coach prof doç dr`, weakRoleList)

// weakRoles take two capitalised words at least: "by Google" is a
// company, "Japonya'dan gelen Örnek Kişi" a person.
var weakRoles = newWordSet(weakRoleList)

const weakRoleList = `by with gelen ünlü değerli tanınmış`

// talkWords follow a person with "-la/-le" ("Örnek Kişi'yle söyleşi").
var talkWords = newWordSet(`söyleşi söyleşisi sohbet sohbeti buluşma buluşması imza röportaj`)

// comitative are the "with" suffixes after an apostrophe.
var comitative = newWordSet(`la le yla yle`)

// honorifics follow a person ("Örnek Bey", "Örnek Hoca", "Örnek Sensei").
var honorifics = newWordSet(`bey beyefendi hanım hanımefendi hoca hocam hocamız hocası usta ustası sensei shihan
	efendi abla ağabey abi`)

// afterNameWords follow a person or a person's possessive: "Örnek Kişi
// anısına", "Örnek Kişi'nin öncülüğünde", "Örnek Kişi yönetiminde",
// "Örnek Kişi tarafından".
var afterNameWords = newWordSet(`anısına anısı anısını anma anması anıyoruz anmak anmaya anarak öncülüğünde
	önderliğinde liderliğinde yönetiminde rehberliğinde eşliğinde katılımıyla katılımlarıyla moderatörlüğünde
	sunumuyla anlatımıyla konuşmasıyla yorumuyla imzasıyla koordinatörlüğünde danışmanlığında başkanlığında
	eğitmenliğinde tarafından himayesinde şefliğinde yönetmenliğinde memorial`)

// connectors join two people ("Örnek Kişi ve Örnek Kişi").
var connectors = newWordSet(`ve and`)
