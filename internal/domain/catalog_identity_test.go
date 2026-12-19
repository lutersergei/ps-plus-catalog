package domain

import (
	"testing"

	"github.com/stretchr/testify/require"
)

func TestNormalizeConceptID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		raw  string
		want string
	}{
		{
			name: "обычный положительный идентификатор",
			raw:  "10001404",
			want: "10001404",
		},
		{
			name: "ведущие нули и пробелы удаляются",
			raw:  " 00234709 ",
			want: "234709",
		},
		{
			name: "нулевое значение отклоняется",
			raw:  "0",
			want: "",
		},
		{
			name: "несколько нулей отклоняются",
			raw:  "000",
			want: "",
		},
		{
			name: "отрицательное число отклоняется",
			raw:  "-123",
			want: "",
		},
		{
			name: "нецифровые символы отклоняются",
			raw:  "1000abc",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, NormalizeConceptID(tt.raw))
		})
	}
}

func TestExtractConceptID(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name string
		url  string
		want string
	}{
		{
			name: "URL концепта с локалью tr-tr",
			url:  "https://store.playstation.com/tr-tr/concept/10001404",
			want: "10001404",
		},
		{
			name: "URL концепта с другой локалью, завершающим слэшем, query и fragment",
			url:  "https://store.playstation.com/ru-ua/concept/00227431/?smcid=pdc#details",
			want: "227431",
		},
		{
			name: "URL концепта без сегмента локали",
			url:  "https://store.playstation.com/concept/234709",
			want: "234709",
		},
		{
			name: "URL продукта отклоняется",
			url:  "https://store.playstation.com/tr-tr/product/EP4295-PPSA02776_00-SYBERIA4PS5000EU",
			want: "",
		},
		{
			name: "небезопасный HTTP отклоняется",
			url:  "http://store.playstation.com/tr-tr/concept/10001404",
			want: "",
		},
		{
			name: "посторонний хост отклоняется",
			url:  "https://example.com/tr-tr/concept/10001404",
			want: "",
		},
		{
			name: "лишний сегмент пути отклоняется",
			url:  "https://store.playstation.com/tr-tr/concept/10001404/extra",
			want: "",
		},
		{
			name: "некорректный префикс вместо локали отклоняется",
			url:  "https://store.playstation.com/catalog-items/concept/10001404",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, ExtractConceptID(tt.url))
		})
	}
}

func TestStrictListingTitle(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		left  string
		right string
		equal bool
	}{
		{
			name:  "совпадение с разным регистром и лишними пробелами",
			left:  "Syberia - The World Before",
			right: "  syberia -  the   world before ",
			equal: true,
		},
		{
			name:  "версия с вертикальной чертой не склеивается с базовой",
			left:  "GRIS",
			right: "GRIS | PS4 & PS5",
			equal: false,
		},
		{
			name:  "суффикс платформ сохраняет различие",
			left:  "Deliver Us The Moon",
			right: "Deliver Us The Moon PS4 & PS5",
			equal: false,
		},
		{
			name:  "переименование издания не совпадает",
			left:  "Fallout 76",
			right: "Fallout 76 PS4 & PS5",
			equal: false,
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.equal, StrictListingTitle(tt.left) == StrictListingTitle(tt.right))
		})
	}
}

func TestMergePlatforms(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name  string
		lists [][]string
		want  []string
	}{
		{
			name:  "объединение PS5 и PS4 без дублей и в стабильном порядке",
			lists: [][]string{{"PS5"}, {"PS4", "PS5"}},
			want:  []string{"PS4", "PS5"},
		},
		{
			name:  "пустые элементы отбрасываются",
			lists: [][]string{{" ", "PS4"}, nil, {"PS5"}},
			want:  []string{"PS4", "PS5"},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			t.Parallel()
			require.Equal(t, tt.want, MergePlatforms(tt.lists...))
		})
	}
}
